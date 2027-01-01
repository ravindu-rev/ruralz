# Ruralz Foundation Pack

This file is **binding** for every document under `docs/` and for the code: use these names, kinds, phases, Policy types, commands and facts verbatim.

## 1. Product facts

| Fact | Value |
|---|---|
| Product | **Ruralz**, an open-source API gateway written in Go |
| Positioning | An open-source API gateway where every feature, including the control plane and console, is free (Apache-2.0, no feature gating) |
| Business model | Revenue only from **Ruralz Cloud** (managed control plane / hosting) and commercial support. No feature gating, no license keys, no "enterprise" build |
| Legal owner | **Revington** (https://revington.co). Copyright 2026 Revington. "Ruralz" is a trademark of Revington |
| Source | `https://github.com/ravindu-rev/ruralz` (monorepo); remote `git@github.com:ravindu-rev/ruralz.git` |
| License | Apache-2.0 for all components; DCO sign-off for contributions |
| Four differentiators (verbatim) | (1) **WASM plugin system**, (2) **AI/LLM gateway**, (3) **built-in control plane + GitOps**, (4) **multi-protocol native** |
| FIPS build | A build flavor (`GOFIPS140`, Planned (M5)) with the same features and license as the default build, published as separate artifacts; "no enterprise build" means no feature difference, not a single binary |
| Ruralz Cloud tenancy | One dedicated `ruralz-control` and Control Store per customer; provisioning and billing read only public interfaces (REST API, metrics, OpenTelemetry signals), so no cloud-only hook exists |

## 2. Canonical names

| Thing | Canonical name | Identifier / artifact | Never write |
|---|---|---|---|
| Product | Ruralz | None | RuralZ, RURALZ, ruralz (as product name) |
| Data plane | **Ruralz Gateway** | binary `ruralzd`; image `ghcr.io/ravindu-rev/ruralzd` | "the proxy", "gateway node" (use **Node**), "data plane binary" |
| Control plane | **Ruralz Control** | binary `ruralz-control`; image `ghcr.io/ravindu-rev/ruralz-control` | "controller", "management plane", "control server" |
| Web UI | **Ruralz Console** | served by `ruralz-control` at `/console` | "dashboard", "UI", "admin panel" |
| CLI | `ruralz` | `ruralz <noun> <verb>`; registry in section 9 | `ruralzctl`, `rz` |
| Go module | `github.com/ravindu-rev/ruralz` | `cmd/ruralzd`, `cmd/ruralz-control`, `cmd/ruralz-control-kube` (the Helm chart's helper), `cmd/ruralz`, `internal/`, `pkg/`, `api/`, `sdk/` | None |
| Config unit | **Bundle** (source directory rooted at `ruralz.yaml`) | `apiVersion: ruralz/v1beta1`; mirrored CRDs use `ruralz.io/v1alpha1` and `ruralz.io/v1beta1` | "config tree", "manifest" |
| Immutable built config | **Revision** (content-addressed digest of a Bundle rendered for one Environment; section 8.1) | display `rev-<12 hex>`; wire and storage `sha256:<64 hex>` | "version", "release" (for config) |
| Configuration a Node serves now | **active Revision** (section 8.2) | the Node's current compiled snapshot | "current config", "live config" |
| Delivery of a Revision to a Cluster (Control mode only) | **Rollout** | states: `pending`, `canary`, `progressing`, `paused`, `complete`, `rolled-back`, `failed` (section 8.3) | "deploy", "push" |
| Plugin ABI | **Plugin ABI v1** | `ruralz.plugin.v1` | proxy-wasm (only when discussing the compatibility adapter) |
| CP-to-DP protocol | **Control Stream** | gRPC `ruralz.control.v1.ControlStream`; every Node dials `ruralz-control` on 8091, over mTLS with its enrollment certificate except for the one-time token `Enroll`, which uses server-authenticated TLS with a pinned server CA (section 8.4) | xDS, "sync protocol", "config push protocol" |
| Shared runtime state | **State Store** | drivers: `memory` (single Node), `redis` (Redis / Valkey / Dragonfly, RESP3) | "cache cluster", "Redis" as a concept name |
| Control-plane persistence | **Control Store** | Raft-replicated metadata (embedded `hashicorp/raft` with `raft-boltdb/v2` on bbolt, default) plus digest-addressed Revision content and audit segments on Ruralz Control replicas; or `postgres`, optional, Planned (M4: Multi-region), with all of it in a PostgreSQL database; `ruralz control backup` covers all of it | "database", "CP DB" |
| Gateway instance | **Node** | `node.id` (ULID) | "instance", "replica", "pod" (except in Kubernetes context) |
| Group of Nodes with one config | **Cluster** | control-plane kind `Cluster` | "fleet", "pool" |
| Group of Clusters | **Environment** | control-plane kind `Environment` (e.g., `dev`, `staging`, `prod`) | "stage", "tier" (tier is a Consumer concept) |
| Isolated blast-radius unit | **Cell** | one Cluster and its State Store in one Region, optionally with a regional Ruralz Control (section 8.13) | "shard", "partition" |
| Persisted boot configuration | **Last-Known-Good** | `${RURALZ_DATA_DIR}/lkg/` (section 8.2) | "fallback config", "cached config" |
| Default ports | `ruralzd`: **8080** HTTP, **8443** TLS (+ UDP 8443 for HTTP/3), **9901** admin (`/healthz`, `/readyz`, `/metrics`, `/debug/*`, `/config/dump`, `/tap`). `ruralz-control`: **8090** REST API + Console, **8091** Control Stream (mTLS, Nodes dial), **8092** peer transport of replicas and regional relays (mTLS), **8093** CRD conversion webhook, **9902** admin (`/healthz`, `/readyz`, `/metrics`, `/debug/*`). Details in section 8.4 | None | None |
| Env vars | `RURALZ_*` process settings, listed under Process settings below; none changes a Revision. `RURALZ_*` also names script, test and tool inputs, such as `RURALZ_TEST_BIN_DIR`, which never reach a Node and are not process settings | None | None |
| Metrics | `ruralz_<component>_<name>_<unit>` (e.g., `ruralz_http_request_duration_seconds`; counters end in `_total`); OTel semantic conventions for HTTP and `gen_ai.*` | None | None |
| Trace spans | `ruralz.filter.<name>`, `ruralz.upstream.<name>`, `ruralz.route.match` | None | None |
| Error codes | `RZ-<AREA>-<NNN>`; areas `CFG`, `RT`, `UP`, `AUTH`, `RL`, `PLG`, `AI`, `CP`, `STS`, with meanings and registry owners in section 8.6 | None | None |
| Principles | `P1`..`P10` (defined once in `docs/vision/01-vision-and-positioning.md`) | None | None |
| ADRs | `ADR-NNNN`, files `docs/adr/NNNN-<slug>.md` | None | None |
| Open questions | `OQ-<docslug>-<n>` (e.g., `OQ-data-plane-3`) | None | "TBD", "TODO" |
| Milestones | **M0** Foundations · **M1** Core gateway · **M2** WASM + Control/GitOps · **M3** AI gateway + gRPC/GraphQL/WS/SSE + HTTP/3 · **M4** Event protocols + multi-region · **M5** Enterprise hardening (SSO/SAML for Console, FIPS build, monetization hooks) | tag features `Planned (Mx)`, design-complete ones included, until the milestone exits and its release ships; one pass then removes that milestone's tags: a shipped capability carries no tag, its design text states it, and the Feature Catalog records the release that shipped it. A milestone can exit per track, each on its own exit criteria, and with its last track; an item a track serves at its own exit is tagged with that track, `Planned (Mx: <track>)`, and loses the tag when the track exits ([Release milestone and tracks](../engineering/02-repository-layout-and-conventions.md#release-milestone-and-tracks)) | "v1", "v2", "phase 2", "GA" as a milestone |

**Process settings.** A Node reads them once at start, so a change needs a restart or a Zero-Downtime Upgrade. `ruralz-control` reads `RURALZ_CONFIG`, `RURALZ_DATA_DIR`, `RURALZ_LOG_LEVEL`, the three `RURALZ_ADMIN_*` file and directory settings, `RURALZ_BIND_LOOPBACK` and `RURALZ_ADVERTISE` the same way, and takes no flags or arguments. Neither does `ruralzd`: given one, it reads no setting, writes its usage text, in which each setting that it knows begins a line, and exits 2.

| Setting | Meaning |
|---|---|
| `RURALZ_CONFIG` | Configuration source of a Node, whose scheme selects its mode: a path in file mode, `oci://` in OCI file mode and `ruralz-control://HOST:PORT`, the address to dial, in Control mode, with a second `HOST:PORT` after a comma for while the first serves no Control Stream, Planned (M4: Multi-region); for `ruralz-control`, its process configuration file, which `ruralz control restore` reads for the Control Store's driver and the key-encryption keys, and `ruralz control join` for the driver |
| `RURALZ_DATA_DIR` | Directory of the Node's durable state (section 8.11), or of a Ruralz Control replica's Control Store, with `postgres` the content that it serves, its server ID and local certificates, or what a regional relay keeps, Planned (M4: Multi-region); default `/var/lib/ruralz`, which is also the default `--data-dir` of `ruralz node drain`, `ruralz control serve`, `ruralz control join` and `ruralz control restore` |
| `RURALZ_LOG_LEVEL` | Process log level |
| `RURALZ_STATE_STORE_URL` | Fallback source for Gateway `spec.stateStore.url` when `stateStore` is absent (else `memory` with a startup warning), and the conventional `secretRef` name with `provider: env` |
| `RURALZ_ADMIN_TOKEN_FILE` | File holding the operator token, accepted on every admin path of 9901, and of 9902 on `ruralz-control`; also the `ruralz` CLI's default `--admin-token-file` |
| `RURALZ_ADMIN_METRICS_TOKEN_FILE` | File holding a token accepted on `/metrics` only |
| `RURALZ_ADMIN_TLS_DIR` | Certificate and key the admin port serves TLS with; its client CA also admits client certificates |
| `RURALZ_ADMIN_URL` | Read by the `ruralz` CLI only, never by a Node: the default `--admin`, a Node's admin base URL, of the commands that call a Node's admin port |
| `RURALZ_BIND_LOOPBACK` | `true` or `false`, default `false`: binds every client listener and the admin port to loopback, 127.0.0.1 and ::1, instead of every interface, and a Ruralz Control replica's 8090, 8091, 8092, 8093 and 9902 to 127.0.0.1; `ruralz dev run` and `ruralz test run --bundle` set it, and any other value refuses start |
| `RURALZ_TEST_MESSAGES` | `true` or `false`, default `false`, Planned (M4: Event ingress). `true` makes a Node for tests: its event sources connect to no broker and take the messages that come at [`/test/messages`](../architecture/03-data-plane.md#messages-of-a-test-run) of the admin port. Only `ruralz test run --bundle` sets it, for a Bundle with event sources. It needs `RURALZ_BIND_LOOPBACK=true` and a path in `RURALZ_CONFIG`, without which the Node refuses start, as it does with any other value |
| `RURALZ_SECRET_ROOT` | The only directory `file` references resolve under: absolute, default `/etc/ruralz`. A Node refuses to start when it contains `${RURALZ_DATA_DIR}`, `RURALZ_ADMIN_TLS_DIR`, either admin token file, the MAC key file, the `RURALZ_ENROLLMENT_TOKEN_FILE` file, the `RURALZ_REGISTRY_AUTH_FILE` file or a Vault credential |
| `RURALZ_SECRET_*` | The only names `env` references resolve, besides `RURALZ_STATE_STORE_URL` |
| `RURALZ_FETCH_ALLOW` | Comma-separated addresses and CIDRs that Node connections made for the Bundle may reach although the Node otherwise refuses unspecified, loopback, link-local and cloud metadata addresses; the entry `env-proxy` honors proxy variables, and an unparsable entry refuses start |
| `RURALZ_ZONE` | The Node's failure-zone name, an operator-set token of 1 to 63 characters from `[a-z0-9-]`, default empty; any other value refuses start. The State client compares it with the zones of `stateStore.zones` and `stateStore.cache.zones` to label each call `same`, `cross` or `unknown` |
| `RURALZ_REGION` | The Region the Node runs in, an operator-set token of 1 to 63 characters from `[a-z0-9-]`, default empty; any other value refuses start. A Node serves an `AIModel` with `allowedRegions` only when that set names its Region, so an unset Region fails closed. |
| `RURALZ_STATE_STORE_MAC_KEY_FILE` | Optional State Store entry MAC key: an absolute path, owner-only mode (a file root owns may also be readable by the group a non-root process reads it through), at least 32 bytes, outside `RURALZ_SECRET_ROOT`. With it, every opaque entry the Node stores for others (such as Response Cache entries) carries an HMAC-SHA-256 tag (counters carry none), and a missing or wrong tag reads as a miss; every stored entry records whether it is tagged, so a Node without the key reads a tagged entry as a miss; rotating the key needs a restart and turns existing entries into misses. The key also tags the IDs of state that an AI provider stores for a caller, so a new key refuses IDs tagged under the old one |
| `RURALZ_ENROLLMENT_TOKEN_FILE` | File holding the one-time Enrollment token from `ruralz node token`, or in Kubernetes the pod's projected service account token, that a Control-mode Node redeems in `Enroll`: an absolute path outside `RURALZ_SECRET_ROOT`, read again for every Enrollment, and so unused while `${RURALZ_DATA_DIR}/identity/` holds a valid identity. |
| `RURALZ_TRUST_POLICY_FILE` | File holding a file-mode Node's Environment and its OCI Revision and Plugin trust policies (section 8.14), the Plugin trust policy also governing the policy artifacts of `authz.opa` and `authz.cedar` and each `image` a Bundle pins by digest, in either file mode, an absolute path, so a relative one refuses start; YAML read through the restricted YAML profile, JSON accepted, an unknown key or invalid file refusing start; unset means an empty policy, so `enforce` rejects every signed pull, and a Control-mode Node with it set refuses to start, since its Plugin trust arrives in anchor sets. |
| `RURALZ_REGISTRY_AUTH_FILE` | File holding the registry credentials of the Node's OCI pulls, in the container credential file format; each credential is sent only to its registry host; outside `RURALZ_SECRET_ROOT`. |
| `RURALZ_OCI_POLL_INTERVAL` | Poll interval of a file-mode Node's `oci://` tag: a duration from 10 s to 1 h, default 60 s (target); each wait is drawn uniformly from half to one and a half intervals, and after a failed poll a full-jitter backoff runs from one interval doubling to ten (target); an `@sha256:` reference is fetched until it activates, then never polled; a value outside the range refuses start. |
| `RURALZ_REVOCATION_FILE` | A file-mode Node's revocation entries: an absolute path, so a relative one refuses start, to a JSON file of at most 100,000 entries and 64 MiB (target) in the REST API's form, re-read on change, an invalid file keeping the last valid list and raising `revocation_file_stale`; a file missing or invalid at start refuses start; unsigned, as the operator's filesystem is the trust root in file mode. A Control-mode Node with it set refuses to start, since its revocations arrive in the signed feed. |
| `RURALZ_VAULT_ADDR`, `RURALZ_VAULT_ALLOWED_PREFIXES`, `RURALZ_VAULT_CA_FILE`, `RURALZ_VAULT_AUTH`, `RURALZ_VAULT_AUTH_PATH`, `RURALZ_VAULT_ROLE`, `RURALZ_VAULT_ROLE_ID_FILE`, `RURALZ_VAULT_SECRET_ID_FILE`, `RURALZ_VAULT_TOKEN_FILE` | The Node's Vault client for `secretRef` provider `vault`: the `https` address, the required comma-separated API path prefixes references may read, an optional CA bundle, the method (`kubernetes`, `approle` or `token`) and its mount, by default the method's name; `kubernetes` presents the Pod's service account token for `RURALZ_VAULT_ROLE`, `approle` reads its role ID and secret ID files, and `token` reads the agent sink file; every file lies outside `RURALZ_SECRET_ROOT`. |
| `RURALZ_ADVERTISE` | A Ruralz Control replica's peer address, `HOST:PORT` with the 8092 port its peers dial, which its peer certificate names: required on the first `ruralz control serve` of an empty data directory, which stores it; later serves read it from the data directory, and a value naming another address refuses start. With the `postgres` Control Store only a regional relay dials it: the address names the replica, and its host is in the replica's certificates. A regional relay, Planned (M4: Multi-region), has the address of its 8091 from `ruralz control join`, so the setting may only repeat that |
| `RURALZ_GEOIP_DATABASE_FILE` | Optional MaxMind-format database file of `authz.geoip`: an absolute path, so a relative one refuses start. The Node reads the file at start and again whenever it changes, keeps the last valid database while the file cannot be read or is not valid, and raises `geoip_database_stale` then; unset, every `authz.geoip` Policy cannot decide (403 RZ-AUTH-015). |

## 3. Resource model (fixed kinds)

All configuration is a set of resources: `apiVersion: ruralz/v1beta1`, `kind`, `metadata` (`name`, `labels`, `annotations`), `spec`. `docs/architecture/02-configuration-model.md` owns the envelope, every kind's `spec` fields and the Policy type registry. Each Policy type's `spec.config` schema is authored by its feature document and registered and published by the Configuration model, which fixes the `config` fields it uses itself; a registered `config` field counts as defined in the Configuration model for style guide section 5. No document may invent any other field; proposals go to Open questions.

**Scope:** *Bundle* means delivered in a Bundle to the Nodes of every target Cluster and covered by the Revision digest. *Control plane only* means read by Ruralz Control (and by CLI renders) and never part of a Bundle or its digest (RZ-CFG-017).

| Kind | Scope | Purpose |
|---|---|---|
| `Gateway` | Bundle | Exactly one per Bundle, declared in `ruralz.yaml` (RZ-CFG-016). Listeners (`http`, `https`; `http3` on `https`; `mqtt` and `mqtts` Planned (M4: Event ingress)), event sources (Planned (M4: Event ingress)), TLS, admin, telemetry, global limits (including the Node-wide Plugin memory cap `limits.maxPluginMemoryBytes`, section 8.11), State Store connection, Gateway-scoped Policies |
| `Route` | Bundle | Match (hosts, path, methods, headers, gRPC service/method, GraphQL operation, topic, CEL `when`) → attached Policies → one or more Upstreams, directly, through `composition` (`aggregate`, `sequential`, `conditional`) or through `graphql` (a federated supergraph or a fixed operation). `topic` matching is Planned (M4: Event ingress), for the messages of the event sources that the Route names and of MQTT listeners |
| `Upstream` | Bundle | Target service: Endpoints or discovery (`dns`, `kubernetes`), protocol (`http`, `grpc`, `graphql`, `websocket`, `kafka`, `nats`, `mqtt`, `ai`), HTTP version, load balancing, health checks, retries, circuit breaker, TLS, gRPC descriptors, WebSocket mode, upstream-leg Policies |
| `Policy` | Bundle | Named, reusable configuration of one registered `type` (section 10) for a Filter or a Plugin. Attachable to `Gateway`, `Route`, `Upstream`. Precedence is per slot (section 8.12): a Route Policy replaces a Gateway Policy in the same slot unless that Gateway Policy sets `overridable: false`; Policies in different slots stack; Upstream-scoped Policies apply to the upstream leg only |
| `Plugin` | Bundle | WASM Plugin: OCI reference with required digest, `abi: ruralz.plugin.v1`, Phases it implements, requested Capabilities, config schema, resource limits |
| `Consumer` | Bundle | Caller identity: API keys (stored hashed; a `secretRef`-held key is hashed by the Node at load and only the hash is kept in memory), JWT subject/claim binding, OAuth client; tier, quotas, tags |
| `AIProvider` | Bundle | LLM provider: credentials (an API key through `secretRef`, OAuth2, or AWS SigV4 for `bedrock`), base URL, dialect (`openai`, `anthropic`, `gemini`, `bedrock`, `mistral`, `ollama`), allowed beta features, pricing table, token estimate ratios, region |
| `AIModel` | Bundle | Virtual model name → ordered candidates (provider + model) with strategy (`weighted`, `latency`, `cost`, `fallback`), token and attempt limits, allowed Regions, fallback on content policy, content capture, cache settings |
| `Environment` | Control plane only (the CLI also reads it from `--environments` files) | Groups Clusters; selects `overlays/<env>/` and non-secret variables; promotion path for source commits (each Environment renders its own Revision) |
| `Cluster` | Control plane only | Rollout target: enrolled Nodes in one Environment sharing one Revision; `spec.rollout` (`all-at-once` or `canary`, `autoRollback`, external `gates[]`) |

**Vocabulary:** a **Policy** is configuration; a **Filter** (built-in, Go) or a **Plugin** (WASM) is the implementation that a Policy configures.

## 4. Filter Chain phases (fixed)

`onRequestHeaders → onRequestBody → onRoute → onUpstreamRequest → onUpstreamResponseHeaders → onUpstreamResponseBody → onResponse → onLog`

plus the streaming hook **`onChunk`**, invoked per SSE event, WebSocket message, gRPC stream message, GraphQL subscription event or LLM token chunk in either direction.

- The match fixes the Route before `onRequestHeaders`, from headers alone except for `match.graphql`, which reads a body prefix of at most 64 KiB (target); other body-dependent criteria choose only among the Route's Upstream legs or `AIModel` candidates in `onRoute`.
- Each GraphQL operation on a WebSocket is admitted like a request: `ratelimit`, `quota`, `onRequestBody` and `onUpstreamRequest` run once per operation, and a denial ends that operation, not the session.
- Filters and Plugins MAY short-circuit (produce a response) in any request Phase, `onRequestHeaders` through `onUpstreamRequest`, skipping to `onResponse` and `onLog`.
- After the response is committed, a failure in `onChunk` either ends the stream (`failureMode: closed`: SSE `error` event, WebSocket close 1011, a gRPC trailer status, a GraphQL `error` message or HTTP/2 `RST_STREAM`) or passes the chunk (`open`).
- `onLog` is read-only: it cannot modify the response, and a failure there is recorded in telemetry only.
- `onChunk` never calls the State Store (section 8.7).
- A message that a Node takes from a topic or that a device publishes on an MQTT listener, both Planned (M4: Event ingress), is a request of its own on a `match.topic` Route, never a chunk ([ADR-0020](../adr/0020-per-message-routing.md)). The one Policy that `mqtt.authentication` of an MQTT listener names runs in `onRequestHeaders` at the MQTT CONNECT, before there is a Route.

## 5. Configuration format (ADR-0003)

- **YAML 1.2** with a published **JSON Schema (draft 2020-12)** in two generated views (authoring, rendered); JSON is accepted as a strict subset, through the same loader, yielding the same Revision digest. Kubernetes-style resource model (`apiVersion`/`kind`/`metadata`/`spec`).
- Restricted YAML profile, read by Ruralz code written for YAML 1.2.2: the loader rejects non-UTF-8 input, byte order marks and YAML syntax errors (RZ-CFG-001), duplicate keys (RZ-CFG-002), anchors, aliases and merge keys (RZ-CFG-003) and custom tags (RZ-CFG-004); `yes` and `on` are strings.
- Env substitution: `${VAR}` and `${VAR:-default}`; `$${` escapes a literal. It runs once, after overlay merge and before schema validation, on parsed scalars, and is forbidden in keys, `apiVersion`, `kind`, `metadata.name`, references, `SecretValue` and CEL fields (RZ-CFG-011). Secrets ONLY via `secretRef` (providers `env`, `file`, `kubernetes`, `vault`), never inline.
- Secret limits: on a Node, a `file` reference resolves only under `RURALZ_SECRET_ROOT` and an `env` reference only for `RURALZ_STATE_STORE_URL` and `RURALZ_SECRET_*` names (section 2). Every secret field has a static destination: `auth.upstream-oauth2` `clientSecret` is sent only to the origin of its `tokenUrl`, `stateStore.url` and `stateStore.cache.url` only to the State Store, and `AIProvider` `credentials.apiKey` and `credentials.sigv4.sessionToken` only to the origin of its `baseUrl`; every other secret (TLS keys, CA bundles, CRLs, Consumer API keys, SigV4 secret access keys) never leaves the Node. One `secretRef` used with two destinations is RZ-CFG-041, and adding a reference or changing a destination has diff impact `security`.
- A Bundle is a directory rooted at `ruralz.yaml`. Base files form a union read in lexical byte order of their relative paths; a duplicate identity `(kind, metadata.name)` is RZ-CFG-008. Only `overlays/<env>/` patches resources, with Kubernetes strategic-merge semantics driven by the schema's `x-ruralz-list` types (`map`, `orderedMap`, `set`, `atomic`); at most one overlay applies per render.
- Rejected: HCL (weak schema/IDE story, no CRD path), JSON-only (no comments, poor diffs).
- YAML keys are `camelCase` (the overlay directive `$patch` is the only exception); kind names are `PascalCase`.

## 6. Architecture summary (quote verbatim where a summary is needed)

> Ruralz is an Apache-2.0 API gateway written in Go with two runtime components and one CLI. **Ruralz Gateway (`ruralzd`)** is the stateless data plane: it terminates HTTP/1.1, HTTP/2, HTTP/3, gRPC, GraphQL, WebSocket, SSE and event protocols (Kafka, NATS, MQTT), matches requests to **Routes**, runs an ordered **Filter Chain** of built-in Filters and sandboxed **WASM Plugins**, and forwards to **Upstreams** (including LLM providers) with load balancing, retries and circuit breaking. All shared or durable runtime state (Rate Limits, Quotas, Token Budgets, caches, sessions) lives in an external **State Store** (`redis` for Redis, Valkey or Dragonfly; `memory` for a single Node), and each Policy makes at most one blocking State Store round trip before the response is committed, so Nodes can be added or removed without coordination. **Ruralz Control (`ruralz-control`)** is the optional control plane: it validates Bundles from Git, renders them into immutable content-addressed **Revisions**, and delivers **Rollouts** to one or many **Clusters** over an mTLS gRPC **Control Stream** that each Node dials, with ACK/NACK semantics; it hosts the **Ruralz Console**, RBAC, audit log and Drift detection, and keeps its operational state in a Raft-replicated **Control Store**. Nodes keep serving their active Revision while Ruralz Control is unavailable, boot **Last-Known-Good** configuration after a restart, and can run without Ruralz Control by watching a Bundle directory or pulling a Revision from an OCI registry. Configuration is YAML (JSON accepted) using a Kubernetes-style resource model (`apiVersion: ruralz/v1beta1`, `kind`, `metadata`, `spec`) validated by a published JSON Schema. The **`ruralz` CLI** validates, diffs, renders, exports and tests Bundles, drives Rollouts, and builds, tests and publishes Plugins. Every feature, including Ruralz Control and Ruralz Console, is free and open source; revenue comes only from a managed cloud and support.

## 7. Technology decisions (fixed; details in `docs/engineering/01-tech-stack-and-libraries.md` and ADRs)

| Concern | Decision | ADR |
|---|---|---|
| Language / build | Go 1.27 floor (`go 1.27.3`), `CGO_ENABLED=0`, static binaries. Release and FIPS builds pin the newest Go release through the `toolchain` directive and set no `GOEXPERIMENT`. FIPS variant via `GOFIPS140`. | ADR-0001 |
| License | Apache-2.0 everything; DCO; Revington trademark policy | ADR-0002 |
| Config | YAML 1.2 + JSON Schema, restricted YAML profile, Kubernetes-style resources, strategic-merge overlays | ADR-0003 |
| WASM runtime | wazero: repository `github.com/wazero/wazero`, Go module path `github.com/tetratelabs/wazero` (pure Go). | ADR-0004 |
| Plugin ABI | Custom capability-based Plugin ABI v1 with Extism-style memory/Host Function conventions; proxy-wasm compatibility adapter | ADR-0005 |
| Control Store | Embedded `hashicorp/raft` with `github.com/hashicorp/raft-boltdb/v2` (v2.4.2 or newer) on `go.etcd.io/bbolt`; mutual-TLS peer transport on 8092; MPL-2.0 modules only as named exceptions: `hashicorp/raft`, `raft-boltdb/v2` and, linked through `go-metrics`, `go-immutable-radix` and `golang-lru` are MPL-2.0, and `bbolt`, `go-msgpack/v2`, `go-hclog` and `go-metrics` are MIT; `postgres` optional behind an interface, Planned (M4: Multi-region), for PostgreSQL 15 or newer through `github.com/jackc/pgx/v5` (MIT). | ADR-0006 |
| Control Stream | Own gRPC snapshot+delta protocol with xDS-style ACK/NACK, built with `connectrpc.com/connect` in gRPC mode on both ends; protos gated by `buf breaking`; NOT xDS, NOT go-control-plane | ADR-0007 |
| Rate limiting | Local token bucket per Node at a per-Node ceiling + GCRA in the State Store (single Lua EVAL); fail-open by default with over-admission bounded by N × per-Node ceiling, configurable per Policy (section 8.8) | ADR-0008 |
| HTTP stack | `net/http` (HTTP/1.1, HTTP/2, h2c via `Server.Protocols`) + `quic-go` for HTTP/3; `golang.org/x/net/http2` only for non-deprecated low-level APIs, because its `Server` and `Transport` are deprecated in x/net v0.59.0; no fasthttp. | ADR-0009 |
| Telemetry | OpenTelemetry-first (traces, metrics); `slog` bridge (`otelslog`) for logs, over a pre-stable Logs SDK until OTel Go v1.47.0; `/metrics` through the OpenTelemetry Prometheus exporter on a private `client_golang` registry, fed by an external producer of Ruralz-owned aggregates; only `internal/telemetry` (and the `internal/testkit/otlpsink` test collector) imports OpenTelemetry | ADR-0018 |
| Expressions / authz | CEL via cel-go, import path `cel.dev/cel-go` (`google/cel-go` is a read-only alias), inline, bounded by its static cost estimate and its runtime cost limit alone; OPA (`opa/v1/topdown`) and Cedar (`cedar-go`) as pluggable authz engines; no Lua. | ADR-0019 |
| GraphQL | `github.com/wundergraph/graphql-go-tools/v2` engine (federation versions 1 and 2, subscriptions) | ADR-0012 |
| Messaging | `twmb/franz-go` (Kafka), `nats.go/jetstream`, `eclipse-paho/paho.golang` (MQTT 5 client); the MQTT server of the embedded broker mode is Ruralz code, `Planned (M4: Event ingress)` | ADR-0013 |
| AI surface | OpenAI-compatible façade **and** native passthrough (Anthropic Messages, Bedrock, Gemini); provider-reported usage is authoritative for billing; tokenizer counts only for pre-admission estimates and the per-request streaming guard; Token Budget reservation and settlement per section 8.9 | ADR-0014 |
| Upgrades | `SO_REUSEPORT` + graceful Drain + readiness gating (the new process reports ready over a Unix socket under `${RURALZ_DATA_DIR}`); HTTP/2 GOAWAY; `SO_ATTACH_REUSEPORT_CBPF` steering through `golang.org/x/sys/unix` empties the closing listener's accept queue; hosts SHOULD also set `net.ipv4.tcp_migrate_req`, which complements steering, and the old process accepts through a 3 s linger (target); in-flight QUIC connections on UDP 8443 are lost and reconnect; no listener socket passing between processes | ADR-0015 |
| Kubernetes | Helm chart + CRDs mirroring the kinds, API group `ruralz.io` (`ruralz.io/v1alpha1` and `ruralz.io/v1beta1`, translated to the Bundle's version by changing only the group); only Ruralz Control watches CRDs; Gateway API conformance deferred | ADR-0016 |
| Artifact signing | Digest verification always; Ruralz Control signs Revisions; CI and Plugin publishers sign with Sigstore; Nodes verify by default (section 8.14) | ADR-0017 |
| gRPC ingress / upstream | `connectrpc.com/connect` (gRPC, gRPC-Web, Connect on `net/http`); `grpc-go` for upstream clients | (tech stack doc) |
| Redis client | `github.com/redis/rueidis`; client-side caching off by default | (tech stack doc) |
| JOSE / OIDC | `github.com/lestrrat-go/jwx/v4` + `github.com/coreos/go-oidc/v3` | (tech stack doc) |
| Revision and Plugin distribution | `oras.land/oras-go/v2` (v2.6.4 or newer), `sigstore/sigstore-go`; keyless signing through Ruralz's own Fulcio, Rekor v1 and timestamp authority clients | (tech stack doc; ADR-0017) |
| Tokenizer | `tiktoken-go/tokenizer`, estimates only | (tech stack doc; ADR-0014) |
| Semantic cache | Vector Sets of Redis 8.4.6 or newer, or valkey-search 1.2 on Valkey 9.0.1 or newer, on the `stateStore.cache` deployment when one is set, else on the main State Store deployment, through dedicated connections, never the auto-pipelined rate-limit and quota connections. Servers without either (Dragonfly, Valkey without the module) cannot serve it: the Policy then behaves as a State Store failure under its `failureMode` (default `open`, cache bypassed) and the Node reports a degraded state. On the `memory` driver the Node searches the vectors itself. | (AI doc) |
| YAML 1.2 parser | Ruralz code in `internal/config/profile`, written for the YAML 1.2.2 productions: it types plain scalars by the YAML 1.2 core schema, refuses duplicate keys, and rejects anchors, aliases, merge keys and custom tags. No YAML module links into a binary; `go.yaml.in/yaml/v3` (MIT and Apache-2.0) serves only the parser's tests, as a differential oracle. | (tech stack doc; ADR-0003) |
| OpenAPI reader | Ruralz code in `internal/cli/openapi`: its own OpenAPI 3.0 and 3.1 document model on `internal/config/profile`, with `$ref` resolution within the document and to relative files, never the network. No OpenAPI module links into a binary. | (tech stack doc) |
| JSON Schema validator | `github.com/santhosh-tekuri/jsonschema/v6` (Apache-2.0): claims draft 2020-12 test-suite compliance, offers a `Vocabulary` API for the `x-ruralz-*` keywords and instance locations for the source map, and builds on the Go 1.27 floor. | (tech stack doc; ADR-0003) |
| Protobuf | `google.golang.org/protobuf` runtime; the pinned `buf` CLI runs version-pinned local `protoc-gen-go` and `protoc-gen-connect-go` plugins, hermetic, with no network at generate time | (tech stack doc; ADR-0007) |
| MaxMind database reader | `github.com/oschwald/maxminddb-golang` reads the local MaxMind-format database of `authz.geoip` | (tech stack doc) |
| AWS SigV4 signer | `github.com/aws/aws-sdk-go-v2`, its `aws` and `aws/signer/v4` packages only, confined to the signer of the `auth.upstream-sigv4` Filter, which `AIProvider` `credentials.sigv4` shares | (tech stack doc) |
| Pending selections | SAML (OQ-tech-stack-and-libraries-19), and the Vault Transit and cloud KMS signer clients the tech stack document selects pending gates G2 and G3 ([Revision signer clients](../engineering/01-tech-stack-and-libraries.md#revision-signer-clients)). A design MAY assume the capability but MUST NOT name a library until the tech stack document adds its catalog row | (tech stack doc) |

Other defaults: State Store drivers are `memory` and `redis` only; another driver needs an ADR. Console is a React/TypeScript SPA embedded in `ruralz-control`. Proxying the wire protocols of Kafka, NATS and MQTT is Not planned. The managed cloud is described only in the vision document's Managed cloud section and one hybrid deployment topology; docs MUST NOT describe cloud-only hooks.

## 8. Definitions and system rules

### 8.1 Bundle and Revision

| Term | Definition |
|---|---|
| Bundle | The source: a directory rooted at `ruralz.yaml` holding `Gateway`, `Route`, `Upstream`, `Policy`, `Plugin`, `Consumer`, `AIProvider` and `AIModel` resources plus optional `overlays/<env>/`. One Bundle renders into one Revision per Environment |
| Rendered Bundle | Output of `ruralz bundle render --env <env>`: one YAML stream with the overlay merged and `${VAR}` substituted; itself a valid one-file Bundle, and the form file-mode Nodes SHOULD load when more than one Node reads it |
| Revision | The SHA-256 digest of one Bundle rendered for one Environment, serialized as `ruralz.canonical.v1`: each resource decoded under its own apiVersion, every schema and registry default (`slot`, `failureMode`, `filterClass`) materialized, hub form normalized and sorted, then RFC 8785 canonical JSON. Equal digests mean equal effective behavior on every Node that accepts them; only `secretRef` values, `RURALZ_*` process settings and the signed revocation list, which Nodes apply outside the digest (section 8.4), differ between Nodes |
| Identifier | Display form `rev-<12 hex>`, the first 12 hex characters of the digest (e.g., `rev-162af81f5de4`), in CLI output, Ruralz Console, logs and prose. The Control Stream, OCI pulls, Last-Known-Good and every verification carry and check the full `sha256:<64 hex>`; a mismatch is RZ-CFG-027 |
| Producers | Ruralz Control builds Revisions from Git, or from a source Bundle and expected digest sent by `ruralz bundle push`, which it re-renders with the Environment's variables (mismatch: RZ-CFG-027). `ruralz bundle build` builds locally. `ruralz bundle push` to an OCI registry publishes a rendered Revision that file-mode Nodes pull by digest |
| Promotion | Moves a source commit, or a bound namespace's object set, not a digest: `Environment.spec.promotion.from` lets a commit roll out only after its Revision for the source Environment reached `complete` |

### 8.2 Active Revision and Last-Known-Good

| Rule | Statement |
|---|---|
| active Revision | The Revision whose compiled snapshot a Node serves now. It changes only by an atomic snapshot swap after the Node verifies the digest and compiles it (Hot Reload); each request stays on its starting snapshot. A detached Node keeps its active Revision and stays ready |
| Candidate | After activation (and the ACK in Control mode, which means active, not durable) the Node writes the Revision and its canonical source under `${RURALZ_DATA_DIR}/lkg/` as a candidate |
| Last-Known-Good | The persisted Revision a Node boots when it cannot obtain configuration at startup; configuration only, never resolved secrets |
| Promotion in file mode | On activation |
| Promotion in Control mode | Level-triggered: every snapshot, delta and heartbeat carries the Cluster's promoted digest (the Revision of its last `complete` Rollout); a Node promotes its candidate to Last-Known-Good whenever its active digest equals the promoted digest, including after a late reconnect, Enrollment or scale-out. A Revision that failed its canary never becomes Last-Known-Good |
| Boot order | (1) Upgrade handover: the predecessor's active Revision from its verified candidate, no boot wait. (2) File mode: a valid Bundle, else Last-Known-Good. (3) Control mode: wait up to 5 s (target) for the Control Stream, then Last-Known-Good (detached). (4) Otherwise not ready |
| Reporting | Heartbeats report each Node's active and Last-Known-Good digests; Drift detection flags laggards |

### 8.3 Rollout states

Rollouts exist only in Control mode; file-mode change delivery (CI replacing a directory or publishing a digest) is not a Rollout.

| State | Meaning | Next |
|---|---|---|
| `pending` | Recorded with its persisted per-Node plan (canary set, batches, each Node's desired digest); queued | `canary` or `progressing`; `ruralz rollout resume` has one that waits for Nodes go on without them |
| `canary` | `strategy: canary` only: `canary.percent` of Nodes run the Revision for `canary.bake` while gates evaluate (signals: heartbeat counters and, for a gate that names one, an external metrics store) | `progressing`, `paused`, `rolled-back`, `failed` |
| `progressing` | Delivering batch by batch; follows `pending` directly under `all-at-once` | `complete`, `paused`, `rolled-back`, `failed` |
| `paused` | Delivery stopped; Nodes stay on their current Revisions. Entered by `ruralz rollout pause`, or with `autoRollback: false` by a deterministic NACK, a failed gate or the lagging threshold | `ruralz rollout resume` continues the persisted plan; `ruralz rollout rollback` gives `rolled-back`, or `failed` |
| `complete` | Every non-quarantined Node ACKed; the Cluster's promoted digest advances | Terminal |
| `rolled-back` | The previous Revision was re-delivered to every Node that activated the new one, after a deterministic NACK, failed gate or lagging threshold with `autoRollback: true`, or after `ruralz rollout rollback` | Terminal |
| `failed` | Only the revert itself could not finish, from any state that reverts: `canary`, `progressing` or `paused`; pages an operator | Terminal |

A deterministic NACK is an `RZ-CFG-<NNN>` error that reproduces from the Revision; it fails the gate at once. A transient NACK (fetch, resource, timeout) is retried with backoff, then the Node is marked lagging and quarantined; the Rollout continues unless more than max(1, 5% of the batch) of a batch lags (target). A reconnecting Node receives the Revision its plan assigns, so reconnect storms cannot bypass a canary. Batch sizing and gate values belong to Control plane and GitOps.

### 8.4 Control Stream, ports and HTTP/3

Every Node dials `ruralz-control:8091` (gRPC `ruralz.control.v1.ControlStream`: a one-time token `Enroll` over server-authenticated TLS, then mTLS with its per-Node enrollment certificate); Ruralz Control never dials a Node, so Nodes work behind NAT and egress-only firewalls. Snapshots, deltas and the promoted digest flow down; ACK or NACK (digest and code) and heartbeats (active and Last-Known-Good digests, schema level per apiVersion) flow up. The signed revocation list also flows down, as leader-signed entries and high-water marks outside the Revision digest (section 8.1), and each Node answers with an `Ack` it signs; a file-mode Node reads its entries from a watched file. Reconnects use exponential backoff with full jitter and present the active digest; Ruralz Control answers with nothing, a delta or a full snapshot, and MAY shed reconnects.

| Port | Process | Purpose | Authentication |
|---|---|---|---|
| 8080 | `ruralzd` | HTTP listener | Consumer credentials per Policy |
| 8443 TCP and UDP | `ruralzd` | TLS listener; UDP carries HTTP/3 when `http3: true` | TLS or QUIC; Consumer credentials |
| 1883, and 8883 over TLS | `ruralzd` | `mqtt` and `mqtts` listeners, Planned (M4: Event ingress): the ports that MQTT has for them, which a Bundle names and a Helm value opens | The credential in the CONNECT of each device, or over TLS its certificate, by the Policy that `mqtt.authentication` names |
| 9901 | `ruralzd` | Admin: `/healthz`, `/readyz`, `/metrics`, `/debug/*`, `/config/dump`, `/tap`, and with `RURALZ_TEST_MESSAGES` `/test/messages`, Planned (M4: Event ingress) | Only `/healthz` and `/readyz` MAY be unauthenticated; binds all interfaces for kubelet probes, or loopback only under `RURALZ_BIND_LOOPBACK` |
| 8090 | `ruralz-control` | REST API and Ruralz Console | Sessions or tokens, RBAC, audit log |
| 8091 | `ruralz-control` | Control Stream server; Nodes dial it, at a replica or at a regional relay | mTLS with the per-Node enrollment certificate for every RPC except `Enroll`, which redeems a one-time Enrollment token over server-authenticated TLS with the server CA the token pins. The server certificate of a regional relay names the relay and its Clusters, and a Node takes it only for its own Cluster |
| 8092 | `ruralz-control` | Peer transport, one ALPN class for each purpose: between replicas Raft (`raft.NetworkTransport` over a Ruralz mTLS stream layer), status reports, forwarded writes and content; from a regional relay, Planned (M4: Multi-region), its state feed, its requests to the leader, and content to fetch. With `postgres` it opens for relays alone | mTLS with Ruralz Control peer certificates, whose role, replica or relay, decides the classes; Node certificates rejected; `Join` from a replica or a relay without a peer certificate redeems a one-time `admin` join token over server-authenticated TLS with a pinned server CA |
| 8093 | `ruralz-control` | CRD conversion webhook: `ConversionReview` requests of the Kubernetes API server and nothing else | TLS with a server certificate of the server CA, whose bundle the CRDs name; the API server presents no credential by default, so the port asks for none, holds no state and serves no other path |
| 9902 | `ruralz-control` | Admin: `/healthz`, `/readyz`, `/metrics`, `/debug/*` | Same rule as 9901 |

A dedicated Raft port, not ALPN multiplexing on 8091, keeps Nodes off peer traffic in firewall rules. HTTP/3 runs through quic-go, is off in FIPS builds (OQ-tech-stack-and-libraries-9), and loses in-flight QUIC connections on a binary upgrade (OQ-system-overview-18).

### 8.5 Readiness

| Endpoint | Meaning |
|---|---|
| `ruralzd` `/healthz` | The process responds |
| `ruralzd` `/readyz` | 200 only when an active validated Revision is loaded, every `secretRef` it uses has resolved, listeners are bound and the Node is not draining. It never fails because the Control Stream is lost or the Node is detached, for any duration, since that would pull every Node during a control-plane incident (an opt-in staleness limit is OQ-system-overview-13). A Node with no usable configuration stays not ready; while no Revision is active, the reasons name the unresolved `secretRef` values and unbound listeners of the boot load being retried, and once one is active a newer Revision that fails never changes readiness |
| `ruralz-control` `/healthz`, `/readyz` on 9902 | Semantics owned by Control plane and GitOps |

### 8.6 Error-code areas

| Area | Meaning | Registry owner |
|---|---|---|
| `CFG` | Configuration parse, validation, render, digest, secret resolution, activation, and Plugin artifact or signature checks, including a feature the running release does not serve (RZ-CFG-040), a compile deadline (RZ-CFG-044), an internal activation fault (RZ-CFG-045), the `authz.opa` and `authz.cedar` engine limits (RZ-CFG-046), the Plugin activation failures, one code per kind (RZ-CFG-047 to RZ-CFG-052), an `authz.opa` module or `authz.cedar` policy that does not compile (RZ-CFG-053), a policy artifact that is unavailable or does not verify (RZ-CFG-054), the rules of AI providers and models, MCP tools, transcoding and federation (RZ-CFG-055 to RZ-CFG-062), content pinned by digest that is unavailable or does not verify (RZ-CFG-063), and a Policy that a Route's protocol cannot run (RZ-CFG-064) | configuration-model |
| `RT` | Request and response handling on a Node outside Upstream legs: Route matching and deadline errors, request size limits and hardening, Node buffer budget or overload, CORS, schema-validation rejections, cache rejections (`only-if-cached` misses of the Response Cache and the Semantic Cache, unsatisfiable ranges), request- and response-Phase Policy failures, composition failures, bodies that are not strict JSON, transcoding and GraphQL operation rejections, streamed-chunk caps, WebSocket multiplexer closes, admin `/tap` limits, unknown admin paths and methods, and requests ended by a snapshot's grace period or a Drain | data-plane |
| `UP` | Upstream legs: connect, TLS, timeout, reset, open breaker, retries exhausted, mid-stream failure, full broker producer buffer, a message or sign-in that a broker refuses | traffic-management-and-resilience |
| `AUTH` | Authentication and authorization decisions, including `authz.*` denials and upstream credential failures | security-and-identity |
| `RL` | Rate Limit and Quota decisions (429; 403 for a missing Consumer quota) | traffic-management-and-resilience |
| `PLG` | Plugin load, trap, limit, Capability and instance-pool failures | wasm-plugin-system |
| `AI` | Model resolution, provider errors, exhausted Provider Fallback, Token Budget, guardrail and data residency decisions | ai-llm-gateway |
| `CP` | Ruralz Control: REST API, Rollout, Enrollment, Control Stream and Control Store errors | control-plane-and-gitops |
| `STS` | A State Store call failed or timed out and the Policy applied `failureMode: closed` | scalability-and-distributed-state |

A rejection uses `STS` when a State Store call failed or timed out, `PLG` when a Plugin trapped or exceeded limits, and otherwise the area of the Policy type; a decision (such as a denial) never uses `STS`. Data plane owns the error response format.

### 8.7 State Store round trips

1. Before the response is committed, each Policy makes at most one blocking State Store round trip per request, or per GraphQL operation on a WebSocket.
2. A call's timeout is the smaller of the Policy's `stateStoreTimeout` (default: Gateway `spec.stateStore.timeout`) and the time left in the per-request deadline: the Route's largest `stateStoreTimeout`, which only the request's waits for the State Store use up. After it expires, remaining Policies apply `failureMode` without waiting; an open State client breaker skips calls entirely.
3. Consumptive calls (GCRA, Quota check, Token Budget reservation) run in chain order and stop at the first deny: one script when their keys share a hash slot, otherwise sequential round trips. Read-only calls that depend on no earlier Filter MAY share one pipelined batch.
4. Post-commit writes (Response Cache and Semantic Cache stores, Quota and Token Budget settlement) are asynchronous, pass through a bounded per-Node queue and are dropped with a counter when it is full; they never delay a response. The queue keeps one bounded class per kind of write, so a full class drops only its own writes and Plugin writes never displace settlement.
5. `onChunk` never calls the State Store.
6. Any other remote call before commit, such as a Semantic Cache embedding call or a guardrail moderation call to an `AIProvider`, is declared on the Policy with a timeout and `failureMode`, and never runs in `onChunk`.
7. Plugin State Store keys live under `rzplg:<Environment name>:`, apart from every built-in key.

Accuracy bounds for dropped writes belong to Scalability and distributed state.

### 8.8 Rate limiting (ADR-0008)

N_serving is the number of serving Nodes of a Cell, and N_published the Node count Ruralz Control publishes for the Cluster.

- Each Node runs a local token bucket per key at a **per-Node ceiling**: declared on the Policy (`limits[].perNodeCeiling`, authored by Traffic management and resilience), or derived as min(limit, max(10, ceil(2 × limit / N_published))) (target), with 2× headroom for uneven spread and a floor for pinned clients; never learned from peers. With neither (file mode without a declared ceiling, or a Control-mode Node without a count), the ceiling equals the full limit.
- Requests the local bucket denies never reach the State Store; each locally admitted request runs GCRA in one Lua `EVAL` in the State Store, which enforces the global limit. Two cases admit on local buckets alone: a Policy with `config.localOnly: true`, for keys too hot for one shard, and a first-seen key past the per-Node first-seen budget, which gets a 10 s local-only entry (target) at the per-Node ceiling in its own segment of the key table. Both admit at most N_serving × per-Node ceiling per window, even while the State Store is healthy (target). Leased allowances instead of per-request GCRA are OQ-scalability-and-distributed-state-1.
- Fail-open over-admission bound: while the State Store is failing, admission per key is at most N_serving × per-Node ceiling per window (target; Scalability and distributed state owns the bound). A derived ceiling then allows max(1, 2 × limit / N_published) per epoch-aligned window, without carry-over and refilled in 60 steps past one minute (target), so its floor never multiplies admission; a Control-mode Node without a count allows max(1, limit / 100) (target).
- Node count: in Control mode a Node persists the last published count under `${RURALZ_DATA_DIR}` (section 8.11) and hands it to its successor in a Zero-Downtime Upgrade; a count read back after a restart is used, flagged stale, until the next one arrives. File mode has no count: ceilings equal the full limit, the first-seen budget is 200 keys per second per Node (target), and the Node is not degraded.
- `failureMode` defaults to `open` and is configurable per Policy. With the `memory` driver every limit multiplies by the Node count, and a Node warns when its Cluster reports more than one Node.

### 8.9 Token Budgets (ADR-0014)

| Step | Rule |
|---|---|
| Output cap C | The smaller of the client's `max_tokens` and `AIModel` `limits.maxOutputTokens`, or the one that is set; the gateway writes C into the upstream request's output-token limit, so a client asking for more is lowered, never refused. An `AIModel` reachable from a Route with an `ai.token-budget` Policy MUST set `limits.maxOutputTokens` (a validation error the Configuration model registers) |
| Reservation R | Estimated input tokens E plus C or, for a budget in currency, their cost at the prices of the dearest candidate. E is the tokenizer count times the largest `AIProvider` `tokenEstimate` ratio among the model's candidates |
| Admission | The surface decoder parses the request, resolves the model and computes E and C at the start of `onRequestBody`, before any Policy, so nothing is reserved for an invalid request; one atomic State Store call then reserves R only if the remaining budget covers all of R, and otherwise the request is rejected with an `RZ-AI` code. Several budgets reserve by section 8.7 rule 3 |
| Compositions | A `composition` in `aggregate` mode whose steps call `ai` Upstreams reserves once for all of them, before any starts, and settles once on their usage together; the other modes take no Token Budget |
| Commit | Response headers commit at the first content event of the provider's stream, so an attempt that fails before it can still fall back |
| Attempts | A request on a Route with an `ai.token-budget` Policy makes at most `AIModel` `limits.maxAttempts` provider attempts, default 2 (target) |
| Streaming guard | In `onChunk` the Node counts output tokens locally, with no State Store call, and ends the stream when the count passes C by more than 10% (target), a tolerance for tokenizer drift; local counts are never billed |
| Settlement | In `onLog`, asynchronously: charge provider-reported usage (authoritative) or its cost, summed over attempts, and release the rest of R. An attempt that reached the provider and ended without its final usage is charged R, or its partial usage when that is larger, and emits a degraded-state metric. A request without an attempt, and an attempt the provider answered with an error status, are charged nothing |
| Overshoot bound | At most the sum of input-estimate errors across concurrent requests, plus (attempts - 1) x R per concurrent request (hypothesis; SM-10), owned by AI/LLM gateway |

The default `failureMode` is `closed`, as registered. `ruralz ai calibrate` measures the ratios against each provider's own token counts.

### 8.10 failureMode

- Values `open` and `closed`; the registry default of the Policy type applies unless the Policy sets one (section 10).
- `failureMode` is overridable only for non-security Policy types. Security types are closed only, and `open` is RZ-CFG-029: `auth.*` (including `auth.upstream-oauth2` and `auth.upstream-sigv4`), `authz.*`, and `plugin` Policies with `filterClass` `auth` or `authz`. `ai.mcp` is closed only too, since it alone answers its Route.
- It applies when a Filter or Plugin cannot decide: a State Store call fails or exceeds its timeout, a remote dependency such as a JWKS URL fails, a Plugin traps or exceeds limits, or one of the Policy's CEL expressions errors at runtime. For types without dependencies it governs only CEL errors.

| Failure in | `closed` | `open` |
|---|---|---|
| A request Phase, `onRequestHeaders` to `onUpstreamRequest` | 401 or 403 for auth and authz types, otherwise 503; code per section 8.6 | Skip the Policy for this request |
| A response Phase before commit | Replace the response with 502 | Skip; the response passes |
| `onChunk` after commit | End the stream (SSE `error` event, WebSocket 1011, gRPC trailer status, GraphQL `error` message, HTTP/2 `RST_STREAM`) | Pass the chunk |
| `onLog` | Telemetry only | Telemetry only |

### 8.11 Node durable state

A Node persists only the following under `${RURALZ_DATA_DIR}`; all other shared or durable state lives in the State Store.

| State | Location | Notes |
|---|---|---|
| Enrollment identity | `${RURALZ_DATA_DIR}/identity/` | `node.id` (ULID, generated at first boot) and, in Control mode, the per-Node mTLS certificate and key issued at Enrollment, with the trust anchors that verify what Ruralz Control signs; revoked with `ruralz node revoke`; an Enrollment that replaces them brings a new `node.id` |
| Last-Known-Good and candidate | `${RURALZ_DATA_DIR}/lkg/` | Configuration only, with `sequence.json`, the high-water mark of the signed sequences of OCI Revisions in file mode (section 8.14); encrypted secret persistence is OQ-configuration-model-15 |
| Disposable caches | Under `${RURALZ_DATA_DIR}`, layout owned by Data plane | Plugin artifacts, whose compiled code stays in memory and is never persisted ([ADR-0004](../adr/0004-wasm-runtime-wazero.md)), the policy artifacts of `authz.opa` and `authz.cedar` and the content a Bundle pins by digest, verified again when read; deleting them costs only warm-up |
| Process lock and handover | `${RURALZ_DATA_DIR}/lock`, `holder.json`, `admin.json`, `handover.sock` | The holder's file lock, its PID record (`ruralz.holder.v1`), the addresses of its admin API (`ruralz.admin.v1`) and the Unix socket of the Zero-Downtime Upgrade handover protocol (`ruralz.handover.v1`, ADR-0015) |
| Published Node count | Under `${RURALZ_DATA_DIR}`, layout owned by Data plane | The last count Ruralz Control published, used flagged stale after a restart and handed to a successor (section 8.8); Control mode |
| Revocation list | `${RURALZ_DATA_DIR}/revocations.jsonl`, layout owned by Security and identity | The signed revocation entries and high-water mark last received (section 8.4), verified again when read back at boot, so a restart while detached keeps enforcing them; Control mode |

- Only the process holding the file lock on `${RURALZ_DATA_DIR}` writes Last-Known-Good, `holder.json`, `admin.json`, the Enrollment identity, the Node count and the revocation list, and holds the Control Stream for its `node.id` (ADR-0015 handover).
- Enrollment is one-time and off the request path; file mode needs none. In Control mode, a Node without Last-Known-Good stays not ready until it enrolls and receives its first Revision from Ruralz Control; seeding from an OCI-published Revision during an outage is OQ-system-overview-12.
- Gateway `spec.limits.maxPluginMemoryBytes` caps aggregate Plugin memory per Node; at the cap new instances are refused (`RZ-PLG` under the Policy's `failureMode`) and the Node never crashes. WASM plugin system owns the default; the Configuration model registers the field.

### 8.12 Policy precedence

Policies attach by forward reference in `spec.policies`; a Policy never names its targets. Each Route's effective Filter Chain is computed at validation time, never per request:

1. Take the Gateway's `policies` minus the Route's `excludePolicies`. A Gateway Policy of a type that reads one protocol joins only the Routes that serve it, `validation.graphql` those with a `graphql` Upstream or a supergraph, `ai.token-budget` and `ai.guardrail` those with an `ai` Upstream, one that a composition step calls included.
2. Add the Route's `policies`. A Route Policy in the same `slot` as a remaining Gateway Policy replaces it (Route over Gateway); other slots stack. All client authentication types share slot `auth`; additive types default to their own name as slot, so a Route `ratelimit` adds to the Gateway limit. One Policy per slot per scope (RZ-CFG-018).
3. A Gateway Policy with `overridable: false` cannot be excluded or replaced (RZ-CFG-019).
4. Upstream-scoped Policies form one set per Upstream, run only in that upstream leg's Phases and take no part in slot comparison; a type at a disallowed scope is RZ-CFG-020.
5. Within a Phase, order is Filter class (cors, auth, authz, admission, validation, cache, upstream-auth, transform, custom), then scope (Gateway, Route, Upstream), then list position; response Phases run in reverse and `onLog` keeps request order.
6. A request-signing type records its parameters in `onUpstreamRequest`, and the Node signs each attempt at the transport-time signing hook, which runs after the last `onUpstreamRequest` Filter or Plugin and after dialect translation, so no Policy changes a request once it is signed; `auth.upstream-sigv4` signs this way, and so does `AIProvider` `credentials.sigv4`.
7. The Policy that `mqtt.authentication` of an MQTT listener names, Planned (M4: Event ingress), signs a connection in outside every Filter Chain. A Route of that listener skips it where its chain has it too, and has no other Policy of slot `auth` (RZ-CFG-064).

### 8.13 Cells, Regions and regional Ruralz Control

- A **Cell** is one Cluster plus the State Store it uses, in one Region: the blast-radius unit for shared runtime state. A State Store outage degrades only its Cell, and a Cell keeps serving while Ruralz Control is unavailable.
- No request crosses a Region to reach a State Store; each Region's Nodes resolve their own `stateStore.url` through `secretRef`, so Regions share one Revision.
- A **regional Ruralz Control** is a read-only relay of the one Ruralz Control deployment, Planned (M4: Multi-region): `ruralz-control` joined with a token for the role `relay`, which serves one Region's Nodes of the Clusters that its record names: those of the token, until an `admin` changes them. It has no signing key and no Control Store of its own, never leads or votes, gets its state from a replica over 8092, and has the leader decide everything else. Raft voters SHOULD stay in one Region, and a regional Ruralz Control is never on the request path.

### 8.14 Artifact signing (ADR-0017)

| Artifact | Signed by | Verified by | Default |
|---|---|---|---|
| Every Revision and Plugin artifact | Content addressing | Every fetch checks the full sha256 (RZ-CFG-027, RZ-CFG-028) | Always on; not configurable |
| Revision in Control mode | Ruralz Control, when it records the Revision; key rotation owned by Control plane and GitOps | Each Node before activation, against trust anchors received at Enrollment | Always verified; failure is a NACK |
| Revision published to OCI (file mode) | CI, at `ruralz bundle push`, with Sigstore (keyless OIDC or a key), stored as an OCI referrer; the signature binds the Revision's Environment and a monotonic sequence | Each Node before activation, refusing another Environment's Revision, a sequence below its high-water mark (section 8.11) and an equal sequence on another manifest, so a rollback re-pushes the older Revision with a new sequence | `enforce`; `off` must be set explicitly and is a degraded state (metric and warning) |
| Plugin artifact | Its publisher, at `ruralz plugin push`, with Sigstore | `ruralz bundle build` and `validate --online`, Ruralz Control at ingest, Nodes at activation | `enforce`; `ruralz dev run` uses `warn`; `off` is a degraded state |
| OCI policy artifact of an `authz.opa` or `authz.cedar` Policy | Its publisher, with Sigstore | As for a Plugin artifact, under the Plugin trust policy | As for a Plugin artifact |
| `image` that a Bundle pins by digest | Its publisher, with Sigstore | As for a Plugin artifact, under the Plugin trust policy; failure is RZ-CFG-063 | As for a Plugin artifact |
| `file` that a Bundle pins by digest | The Revision's signature, which covers the pin | Every load checks the full sha256 (RZ-CFG-027) | Always on; not configurable |
| Watched Bundle directory (file mode) | Not signed | The operator's filesystem is the trust root | Not applicable |

The trust policy (trusted identities or keys) lives in Ruralz Control's configuration in Control mode, sent to Nodes over the Control Stream, and in the Node's process configuration (`RURALZ_TRUST_POLICY_FILE`, section 2) in file mode; names belong to Security and identity. Verification is offline: trust roots are supplied locally, so air-gapped installs work. Signature failures use an `RZ-CFG` code the Configuration model registers. Release artifact signing (images, SBOM) is separate and owned by Release, versioning and compatibility.

## 9. CLI command registry

Nouns are fixed: `bundle`, `rollout`, `plugin`, `ai`, `dev`, `node`, `control`, `test`, `trust`. `docs/reference/01-cli-and-api-surface.md` MUST list every command below; it MAY add verbs and flags under these nouns, and a new noun needs the owner's decision. `ruralz version` and `ruralz completion` are the only commands outside the noun-verb form. The CLI document defines every flag.

| Command | Purpose | Planned |
|---|---|---|
| `ruralz bundle validate` | Offline validation with source-mapped diagnostics (`--output json`); `--online` adds the Plugin and policy artifact checks and those of pinned images | |
| `ruralz bundle render` | Render for one Environment (`--env`, `--environments`); `--effective --route` prints resolved Filter Chains; `--api-version` converts | |
| `ruralz bundle diff` | Compare two rendered states (Bundle, Revision or a Node's `/config/dump`); exit 0, 1 or 2 | |
| `ruralz bundle build` | Produce a Revision; runs the online stage, the checks of `--online`, unless `--offline` | |
| `ruralz bundle push` | Send a source Bundle and expected digest to Ruralz Control, or publish and sign a rendered Revision in an OCI registry, after the online stage unless `--offline` | |
| `ruralz bundle import openapi` | Generate Routes and Upstreams from an OpenAPI 3.x document | |
| `ruralz bundle export openapi` | Emit an OpenAPI 3.x document for a rendered Bundle's HTTP Routes | |
| `ruralz bundle export postman` | Emit a Postman collection for the same Routes | |
| `ruralz bundle export dot` | Emit a Graphviz DOT graph of Routes, Policies and Upstreams | |
| `ruralz bundle audit` | Report security and best-practice findings, such as Routes without authentication or broad Capabilities | |
| `ruralz test run` | End-to-end tests: declarative request and expected-response cases, kept outside the Bundle, run against a local `ruralzd` or a target URL | `mqtt` and `message` cases Planned (M4: Event ingress) |
| `ruralz rollout start` | Start a Rollout of a Revision to a Cluster | |
| `ruralz rollout status` | Show state, batches, ACKs, NACKs and lagging Nodes | |
| `ruralz rollout pause` | Enter `paused` | |
| `ruralz rollout resume` | Continue a paused Rollout from its persisted plan | |
| `ruralz rollout rollback` | Re-deliver the previous Revision (`rolled-back`) | |
| `ruralz rollout approve` | Approve a promotion when `Environment.spec.promotion.requireApproval` is set | |
| `ruralz plugin init` | Scaffold a Plugin project (plugin generator) | |
| `ruralz plugin build` | Compile a Plugin to WASM | |
| `ruralz plugin test` | Run Plugin tests on the same wazero host as `ruralzd` | |
| `ruralz plugin push` | Publish a Plugin to an OCI registry and sign it | |
| `ruralz plugin inspect` | Show ABI, Phases, Capabilities, digest and signatures | |
| `ruralz ai cost` | Cost attribution from provider-reported usage and pricing tables | |
| `ruralz ai models` | List `AIModel` resources and their candidates | |
| `ruralz ai calibrate` | Measure the `tokenEstimate` ratios of `AIProvider` resources against each provider's own token counts | |
| `ruralz dev run` | Launch a local `ruralzd` on a Bundle directory with Hot Reload | |
| `ruralz dev tap` | Stream redacted traffic from a Node's `/tap` on 9901 | |
| `ruralz node list` | List Nodes with active and Last-Known-Good digests | |
| `ruralz node drain` | Drain a Node | |
| `ruralz node dump` | Save a Node's active configuration from `/config/dump`, secrets omitted | |
| `ruralz node token` | Issue a one-time Enrollment token for a Cluster | |
| `ruralz node revoke` | Revoke a Node's enrollment identity | |
| `ruralz control serve` | Run a Ruralz Control replica (launches `ruralz-control`) | |
| `ruralz control join` | Join a replica to the Raft cluster, or a regional relay to the deployment, over 8092 | Regional relay Planned (M4: Multi-region) |
| `ruralz control backup` | Snapshot the Control Store, including Revision content and audit segments | |
| `ruralz control restore` | Restore a Control Store snapshot | PostgreSQL Control Store Planned (M4: Multi-region) |
| `ruralz control finalize` | Finalize a Ruralz Control upgrade before its timed soak ends | |
| `ruralz control confirm` | Confirm a restored or rebuilt deployment's restore hold | |
| `ruralz control allow` | Change which Clusters a regional relay may serve | Planned (M4: Multi-region) |
| `ruralz trust sign` | Sign an anchor set, root link or retirement record offline with the trust root's key | |

Serving an OpenAPI document from Ruralz Gateway is not a CLI command and stays OQ-vision-and-positioning-11.

## 10. Policy type registry

These are the exact `Policy.spec.type` strings of the Configuration model registry; never write `rateLimit`, `rate-limit`, `apiKey`, `jwt`, `tokenBudget`, `ipfilter` or `geoip`. Scopes: G Gateway, R Route, U Upstream; slot `name` means the Policy's own name.

| `type` | Filter class | Phases | Scopes | Slot | `failureMode`: default; allowed | Planned |
|---|---|---|---|---|---|---|
| `auth.jwt`, `auth.api-key`, `auth.basic`, `auth.mtls` | auth | onRequestHeaders | G, R | `auth` | closed; closed only | |
| `auth.jwt-sign` | auth | onResponse | R | `name` | closed; closed only | |
| `authz.cel` | authz | onRequestHeaders, onRequestBody | G, R | `name` | closed; closed only | |
| `authz.opa`, `authz.cedar` | authz | onRequestHeaders, onRequestBody | G, R | `name` | closed; closed only | |
| `authz.ip` | authz | onRequestHeaders | G, R | `name` | closed; closed only | |
| `authz.geoip` | authz | onRequestHeaders | G, R | `name` | closed; closed only | |
| `ratelimit` | admission | onRequestHeaders | G, R | `name` | open; either | |
| `quota` | admission | onRequestHeaders, onLog | G, R | `name` | open; either | |
| `validation.json-schema` | validation | onRequestBody | R | `validation` | closed; either | |
| `validation.graphql` | validation | onRequestBody | G, R | `graphql` | closed; either | |
| `cors` | cors | onRequestHeaders, onResponse | G, R | `cors` | closed; either | |
| `cache` (Response Cache) | cache | onRequestHeaders, onResponse | R | `cache` | open; either | |
| `headers` | transform | onRequestHeaders, onResponse; at U: onUpstreamRequest, onUpstreamResponseHeaders | G, R, U | `name` | closed; either | |
| `transform.request` | transform | onRequestBody; at U: onUpstreamRequest | G, R, U | `name` | closed; either | |
| `transform.response` | transform | onResponse; at U: onUpstreamResponseBody | G, R, U | `name` | closed; either | |
| `auth.upstream-oauth2` | upstream-auth | onUpstreamRequest | U | `upstream-auth` | closed; closed only | |
| `auth.upstream-sigv4` | upstream-auth | onUpstreamRequest | U | `upstream-auth` | closed; closed only | |
| `ai.token-budget` | admission | onRequestBody, onChunk, onLog | G, R | `name` | closed; either | |
| `ai.semantic-cache` (Semantic Cache) | cache | onRequestBody, onResponse | R | `semantic-cache` | open; either | |
| `ai.guardrail` | validation | onRequestBody, onChunk, onResponse | G, R | `name` | closed; either | |
| `ai.mcp` | transform | onRequestHeaders, onRequestBody | R | `mcp` | closed; closed only | |
| `plugin` | `filterClass` | The Plugin's `phases` | Scopes matching those Phases | `name` | closed; closed only for auth and authz classes | |

IP filtering and GeoIP are built-in types. `authz.ip` allows or denies by CIDR on the client address; deriving that address behind trusted proxies belongs to Security and identity. `authz.geoip` allows or denies by ISO 3166 country from a local MaxMind-format database file, the `RURALZ_GEOIP_DATABASE_FILE` process setting (section 2), read with `github.com/oschwald/maxminddb-golang` (section 7); header enrichment for Upstreams is an Open question of Security and identity. The `geo-block` Plugin example stays valid.

`auth.upstream-sigv4` records its signing parameters in `onUpstreamRequest`, and the Node signs at the transport-time signing hook after the last `onUpstreamRequest` Filter (section 8.12). `auth.jwt-sign` signs JWTs into the buffered Upstream response with a key the Node holds through `secretRef`, never Plugin `config`; it authenticates no client, so it takes its own name as slot and no part in Security and identity's rule that a Route whose every client authentication Policy `when` skips fails with RZ-AUTH-001. `ai.mcp` turns its Route into an MCP Server whose tools are existing Routes, so that Route has no Upstream of its own ([MCP Server](../architecture/06-ai-llm-gateway.md#mcp-server)). `validation.graphql` sets the operation limits of `graphql` Upstreams, whose defaults apply without the Policy ([Operation limits](../architecture/07-multi-protocol.md#depth-complexity-and-persisted-queries)). The `quota` and `ai.token-budget` defaults stand as registered.

## 11. Glossary definitions

`docs/glossary.md` MUST use these definitions (rewording only if the meaning is unchanged) and add canonical spelling and forbidden aliases per term. "Defined in" names the owning document by manifest slug.

| Term | Definition | Defined in |
|---|---|---|
| active Revision | The Revision whose compiled snapshot a Node serves now; replaced only by an atomic swap after validation and kept while the Node is detached from Ruralz Control. | system-overview |
| AIModel | A Bundle kind naming a virtual model that clients request, mapped to ordered provider candidates with a strategy, token limits, allowed Regions and cache settings. | ai-llm-gateway |
| AIProvider | A Bundle kind for one LLM provider account: dialect, base URL, credentials (an API key through `secretRef`, OAuth2, or AWS SigV4), Region, token estimate ratios and pricing table. | ai-llm-gateway |
| Bundle | A source directory rooted at `ruralz.yaml` holding the resources delivered to Nodes, with optional `overlays/<env>/`; it renders into one Revision per Environment. | configuration-model |
| Capability | A named permission in `Plugin.spec.capabilities` that lets a Plugin call one class of Host Functions; anything not granted is denied. | wasm-plugin-system |
| Cell | The blast-radius unit: one Cluster and the State Store it uses in one Region, optionally with a regional Ruralz Control; no request crosses Regions to reach a State Store. | scalability-and-distributed-state |
| Cluster | A control-plane-only kind: a set of enrolled Nodes in one Environment that share one Revision and form one Rollout target. | configuration-model |
| Consumer | A Bundle kind for a caller identity: hashed API keys, JWT subject or claim binding, OAuth clients, a Tier, Quotas and tags. | configuration-model |
| Control Store | Ruralz Control's persistence: its metadata, digest-addressed Revision content and audit segments, replicated by Raft on the Ruralz Control replicas, or with `postgres` in a PostgreSQL database. | control-plane-and-gitops |
| Control Stream | The mTLS gRPC stream `ruralz.control.v1.ControlStream` each Node dials to `ruralz-control` on 8091: snapshots, deltas and promoted digests down; ACK, NACK and heartbeats up. | control-plane-and-gitops |
| Drain | Graceful shutdown of a Node: readiness fails, listeners stop accepting, HTTP/2 GOAWAY is sent, and in-flight requests finish within a bounded time. | zero-downtime-upgrades-and-hot-reload |
| Drift | Any difference between the digest or `/config/dump` a Node reports and the Revision Ruralz Control assigned from its Environment's primary source; Ruralz Control reports it. | control-plane-and-gitops |
| Endpoint | One network address of an Upstream, listed in `endpoints` or found by discovery; never a published API path, which is a Route. | configuration-model |
| Enrollment | The one-time, off-request-path exchange in which a Node obtains its per-Node mTLS certificate from Ruralz Control; the identity persists under `${RURALZ_DATA_DIR}/identity/`. | control-plane-and-gitops |
| Environment | A control-plane-only kind that groups Clusters, selects an overlay and variables for rendering, and gates promotion of source commits. | configuration-model |
| Filter | A built-in Go implementation that a Policy configures and the Filter Chain runs in one or more Phases. | data-plane |
| Filter Chain | The per-Route ordered Filters and Plugins, resolved at validation time from attached Policies and run through the fixed Phases. | data-plane |
| Filter class | A position within a Phase that orders Policies: cors, auth, authz, admission, validation, cache, upstream-auth, transform, custom. | configuration-model |
| Host Function | A function the Plugin host exports to Plugins under Plugin ABI v1, callable only with the matching Capability. | wasm-plugin-system |
| Hot Reload | One Node activating a new Revision without a restart: compile off the request path, then one atomic snapshot swap; in-flight requests keep their snapshot. | zero-downtime-upgrades-and-hot-reload |
| Last-Known-Good | The persisted Revision under `${RURALZ_DATA_DIR}/lkg/` that a Node boots when it cannot obtain configuration; promoted on activation in file mode, at the promoted digest in Control mode. | system-overview |
| Node | One running `ruralzd` process, identified by `node.id` (a ULID); it persists only its enrollment identity, Last-Known-Good, lock and handover files, the last published Node count, its revocation list and disposable caches. | system-overview |
| Phase | One fixed hook of the Filter Chain, from `onRequestHeaders` to `onLog`, plus the streaming hook `onChunk`. | data-plane |
| Plugin | A Bundle kind and the sandboxed WASM artifact it pins by digest, running under Plugin ABI v1 with deny-by-default Capabilities and declared limits. | wasm-plugin-system |
| Plugin ABI | The guest-host contract `ruralz.plugin.v1` (Plugin ABI v1): Extism-style memory and Host Function conventions with Capability checks. | wasm-plugin-system |
| Policy | A named, reusable Bundle resource of one registered `type` that configures a Filter or Plugin and attaches to a Gateway, Route or Upstream. | configuration-model |
| promoted digest | The Revision digest of a Cluster's last `complete` Rollout, sent on every snapshot, delta and heartbeat; a Node promotes to Last-Known-Good when its active digest matches. | control-plane-and-gitops |
| Prompt Cache | Provider-side prompt caching, such as Anthropic `cache_control`, configured on `AIModel` and preserved by native passthrough. | ai-llm-gateway |
| Provider Fallback | Moving an AI request to the next `AIModel` candidate after a defined failure class, only before the response is committed. | ai-llm-gateway |
| Quota | A long-window Consumer allowance (unit requests, tokens or currency) enforced by `quota` or `ai.token-budget`: checked before commit, settled asynchronously. | traffic-management-and-resilience |
| Rate Limit | A `ratelimit` Policy bounding requests per key and window: a local token bucket at the per-Node ceiling plus GCRA in the State Store, or local buckets alone with `config.localOnly`; fails open by default. | traffic-management-and-resilience |
| Region | A cloud or data-center region; its Nodes use their own State Store, and no request crosses a Region to reach one. | scalability-and-distributed-state |
| Response Cache | The `cache` Policy: HTTP-semantics response caching in the State Store, looked up before the Upstream call and stored asynchronously after commit. | traffic-management-and-resilience |
| Revision | The immutable SHA-256 digest of one Bundle rendered for one Environment in `ruralz.canonical.v1` form; displayed as `rev-<12 hex>`, verified in full. | configuration-model |
| Rollout | Ruralz Control delivering one Revision to one Cluster under the Cluster's `spec.rollout` plan with per-Node ACK/NACK; file-mode delivery is not a Rollout. | control-plane-and-gitops |
| Route | A Bundle kind that matches requests and sends them through attached Policies to one or more Upstreams, directly or by composition. | configuration-model |
| Ruralz Console | The React and TypeScript web UI embedded in `ruralz-control`, served at `/console` on port 8090. | control-plane-and-gitops |
| Ruralz Control | The optional control plane, binary `ruralz-control`: builds Revisions from Git, runs Rollouts over the Control Stream, and hosts Ruralz Console, RBAC, audit log and Drift detection. | control-plane-and-gitops |
| Ruralz Gateway | The stateless data plane, binary `ruralzd`; each running process is a Node that terminates client protocols, runs the Filter Chain and forwards to Upstreams. | system-overview |
| Semantic Cache | Gateway-side cache of AI responses matched by embedding similarity, enabled per Route by an `ai.semantic-cache` Policy and stored on the `stateStore.cache` deployment, or on the main State Store without one. | ai-llm-gateway |
| slot | A Policy's precedence key: a Route Policy replaces a Gateway Policy in the same slot unless that one is `overridable: false`; different slots stack. | configuration-model |
| State Store | The external store for shared runtime state (Rate Limits, Quotas, Token Budgets, caches, sessions): driver `memory` for one Node or `redis` for Redis, Valkey or Dragonfly. | scalability-and-distributed-state |
| Tier | A free-form Consumer label (`spec.tier`) that Policies read to select limits or behavior. | configuration-model |
| Token Budget | An `ai.token-budget` Policy that atomically reserves estimated input plus capped output, in tokens or currency, for a Consumer or another key, guards the stream locally and settles with provider-reported usage. | ai-llm-gateway |
| Upstream | A Bundle kind for a target service: Endpoints or discovery, protocol, load balancing, health checks, retries, circuit breaking, TLS and upstream-leg Policies. | configuration-model |
| upstream leg | One Upstream call made for a Route, a weighted target or a composition step; Upstream-scoped Policies run only in that leg's Phases. | configuration-model |
| Zero-Downtime Upgrade | Replacing the `ruralzd` binary: the new process binds with `SO_REUSEPORT` and reports ready, then the old process Drains. | zero-downtime-upgrades-and-hot-reload |

**Forbidden aliases** (case-insensitive, word boundary): names never used for a Ruralz concept. Quoting a third-party term, such as a protocol field name, is allowed.

| Forbidden | Use instead |
|---|---|
| backend (as a Ruralz concept) | Upstream |
| endpoint (as a name for a published API path) | Route |
| controller, management plane | Ruralz Control |
| dashboard | Ruralz Console |
| sync protocol, config push protocol | Control Stream |
| cache cluster | State Store |
| extension, module (for WASM) | Plugin |

## 12. Naming conventions

- Files: kebab-case with two-digit prefix inside each folder (`03-data-plane.md`). ADRs: `NNNN-<slug>.md`.
- CLI: `ruralz <noun> <verb>` from the section 9 registry; formats such as `openapi`, `postman` and `dot` are arguments, not verbs.
- Policy types: the dotted lower-case identifiers of section 10.
- Proto packages: `ruralz.control.v1`, `ruralz.plugin.v1`. Versioned formats: `ruralz.canonical.v1` (Revision serialization), `ruralz.diff.v1` (diff JSON). Go packages: lower-case singular.
- Kubernetes labels/annotations: `ruralz.io/<name>`; CRD API group `ruralz.io`.

## 13. Feature catalog anchor

`docs/features/01-feature-catalog.md` lists every Ruralz feature by category with its milestone (`Planned (Mx)`) or `Not planned` with a reason, the kind, Policy or Filter that implements it, and the owning document. The CLI commands of section 9 and the Policy types of section 10 are its anchors: a feature claimed in any document MUST appear in the catalog.
