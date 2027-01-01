# Security and Identity

## Summary

This document defines how Ruralz protects traffic, identities, secrets and configuration, from the threat model through authorization with CEL, OPA and Cedar to audit events. It owns the `RZ-AUTH` registry, ADR-0017 and ADR-0019. Read it before exposing a Node or granting a Plugin a Capability.

## Scope and non-goals

In scope: every section below, including per-hop transport and identity, `auth.*` and `authz.*` runtime semantics and artifact trust policies ([ADR-0017](../adr/0017-artifact-signing.md)). "Pack" means the [foundation pack](../_meta/foundation-pack.md).

Non-goals:

- Kinds and fields ([Configuration model](02-configuration-model.md)).
- Capability identifiers ([WASM plugin system](05-wasm-plugin-system.md)); Control Stream, Enrollment and RBAC APIs ([Control plane and GitOps](04-control-plane-and-gitops.md), [ADR-0007](../adr/0007-control-stream-protocol.md)).
- Guardrail detectors and residency routing ([AI/LLM gateway](06-ai-llm-gateway.md), [ADR-0014](../adr/0014-ai-api-surface.md)).
- Producing release signatures and SBOMs ([Release, versioning and compatibility](../engineering/04-release-versioning-and-compatibility.md)).
- Curated WAF rule sets, a [product non-goal](../vision/01-vision-and-positioning.md#product-non-goals).

## Threat model and trust boundaries

Per P6 and P9 of [Vision and positioning](../vision/01-vision-and-positioning.md#principles), authentication and authorization fail closed. Assets: credentials, Revisions (holding key hashes), Plugin artifacts, secrets, keys, Enrollment identities, backups, State Store contents, audit log. Adversaries: clients, Plugin publishers, Bundle authors, insiders, network attackers, and compromised Upstreams, providers, relays or Nodes.

*Figure 1: trust boundaries between clients, Ruralz Gateway, Upstreams, Ruralz Control and State Store, labeled with System overview IDs.*

```mermaid
flowchart LR
    subgraph untrusted["Untrusted network"]
        cl["API clients and AI agents"]
    end
    subgraph nodez["Node zone"]
        gw["Ruralz Gateway (ruralzd)"]
        pl["Plugin sandbox (wazero)"]
        adm["Admin port 9901"]
    end
    subgraph infra["Operator infrastructure"]
        ss["State Store"]
        ctl["Ruralz Control"]
        cadm["Admin port 9902"]
        cst["Control Store"]
        rctl["Regional Ruralz Control, Planned (M4: Multi-region)"]
        ops["Operators and CI"]
        otel["OpenTelemetry collector"]
        aud["Audit sink"]
        kapi["Vault and Kubernetes API"]
    end
    subgraph ext["External services"]
        up["Upstreams"]
        ai["AIProviders"]
        idp["IdP and JWKS"]
        oci["OCI registry"]
        git["Git repository"]
    end
    cl -->|"TB-1 TLS or QUIC on 8443, cleartext 8080, Consumer credentials"| gw
    gw -->|"TB-2 Capabilities only"| pl
    gw -->|"TB-3 TLS or mTLS when configured, secretRef"| up
    gw -->|"TB-3 TLS always, provider credentials"| ai
    gw -->|"TB-3 TLS, secrets and discovery"| kapi
    gw -->|"TB-4 TLS when configured, credentials"| ss
    gw -->|"TB-5 8091, certificate or Enroll token, signed Revisions"| ctl
    gw -->|"TB-8 digest and Sigstore"| oci
    gw -->|"TB-10 https only, pinned issuer"| idp
    gw -->|"TB-12 TLS when configured, no secrets"| otel
    ctl -->|"TB-12"| otel
    ctl -->|"TB-14 audit export, at least once"| aud
    ctl -->|"TB-8 digest pulls, host credentials"| oci
    ctl -->|"TB-7 service account, CRD watch"| kapi
    kapi -->|"TB-7 conversion requests to 8093"| ctl
    ops -->|"TB-6 RBAC and audit, 8090"| ctl
    ops -->|"TB-9 token or certificate over TLS, or loopback"| adm
    ops -->|"TB-9"| cadm
    ctl -->|"TB-7 repository credentials, HMAC webhooks"| git
    ctl -->|"TB-11 Raft mTLS 8092, token join; or TLS to PostgreSQL"| cst
    rctl -->|"TB-13 relay certificate, mTLS"| ctl
```

| ID | Threat | Boundary | Mitigation |
|---|---|---|---|
| T1 | Credential guessing, username enumeration, hashing CPU exhaustion, targeted throttling | TB-1 | 128-bit keys; bounded [throttle](#pre-authentication-throttling) with a bucket per presented username; residuals accepted |
| T2 | JWT forgery, leaked IdP key | TB-1, TB-10 | [JWT and OIDC](#jwt-and-oidc); `kid` [revocation](#revocation) entries that last until the key leaves the issuer's JWKS |
| T3 | Spoofed or unavailable JWKS | TB-10 | `https`, pinned issuer, bounded key lifetime |
| T4 | Path confusion | TB-1 | One normalized path; encoded NUL and backslashes rejected ([Request hardening](#request-hardening)) |
| T5 | Address or certificate spoofing | TB-1 | [Client address](#ip-filtering-and-geoip) rule; per-Route `auth.mtls` verification |
| T6 | Revision or Plugin tampering, replay, retagging | TB-5, TB-8 | [Signed Revisions](#signed-revisions-and-plugin-artifacts) |
| T7 | Rogue enrollment | TB-5 | [Enrollment](#enrollment) |
| T8 | Sandbox escape, over-grant, credential harvesting | TB-2 | [Plugin sandbox](#plugin-sandbox) |
| T9 | Secret leakage; spoofed or compromised secret provider | All | [Secrets](#secrets) rule 2; verified TLS; least-privilege provider access |
| T10 | State Store eavesdropping or tampering (poisoned caches, reset limits), cross-user hits | TB-4 | Required credentials, TLS when configured, principal in cache keys; entry MAC ([Secrets](#secrets) rule 9), not on counters; a cache entry never stores a request's `Authorization`, `Proxy-Authorization`, `Cookie` or API-key field, and an entry stored from a request with one is never replayed ([Response caching](09-traffic-management-and-resilience.md#response-caching)) |
| T11 | Stolen session, insider change | TB-6 | [RBAC](#operator-identity-sso-and-rbac), approvals, audit |
| T12 | Resource exhaustion | TB-1, TB-5, TB-6, TB-9, TB-11, TB-13 | [Request hardening](#request-hardening); on the ports of operators, Nodes, replicas and relays, [Admin endpoints](03-data-plane.md#admin-endpoints) and [Port limits](04-control-plane-and-gitops.md#port-limits) |
| T13 | Cross-tenant leakage via Semantic Cache, Prompt Cache or provider resources | TB-1, TB-3 | Principal in cache keys; on Routes with an auth-class Policy, a `prompt_cache_key` per principal, and a stored provider ID accepted only with the tag the Node gave it for that principal; provider server tools refused on budgeted Routes ([Shared provider accounts](06-ai-llm-gateway.md#shared-provider-accounts)). Full isolation takes an account per tenant |
| T14 | Admin exposure, stolen scrape credential, Pod sidecars reading admin paths over shared loopback | TB-9 | [Admin ports](#admin-ports) |
| T15 | Compromised Git account, forged webhook | TB-7 | Branch protection, HMAC, commit signatures |
| T16 | Rogue Ruralz Control replica | TB-11 | Separate peer CA; with the Control Store in PostgreSQL, the key-encryption key, without which nobody hears or writes what the replicas tell each other |
| T17 | Regional relay that somebody took over, or a stale replica: withholding revocations, forging `Ack`s, speaking for Nodes | TB-13 | Signed mark exposes withholding within 30 s (target); the leader holds a relay to the Clusters of its record, and takes the renewal of a Node and the `Ack` of a revocation from it only with the signature of the Node ([Regional relays](#regional-relays)) |
| T18 | Secret exfiltration, SSRF by a Bundle author | TB-3, TB-10 | [Secrets](#secrets) rules 5 to 8, including destination binding (RZ-CFG-041) |
| T19 | Offline guessing of leaked key hashes | TB-8 | Private registries, key length; keyed hashing under OQ-security-and-identity-23 (b) |
| T20 | Prompt injection, exfiltration through a model | TB-3 | Partial detection (`ai.guardrail`, which also refuses input that it cannot read unless its class is allowed, and validation Plugins); residual bounded by least-privilege tool authorization (`authz.cel`), response URL checks and no privileged action on model output |
| T21 | Residency violation in generation, caches or telemetry | TB-3, TB-4, TB-12 | [Compliance](#compliance) fail-closed rule; client steering residual |
| T22 | Authentication skipped by `when` | TB-1 | [Authentication](#authentication) rule 1 |
| T23 | Another client of the CRD conversion webhook, which asks for no credential | TB-7 | It converts what the client sends, reads and keeps nothing, and logs no content; its bounds hold for all clients together ([Conversion webhook](04-control-plane-and-gitops.md#conversion-webhook)); a network policy admits the control plane alone |
| T24 | Administrator of the database of a Control Store, or whoever holds its connection string, Planned (M4: Multi-region) | TB-11 | No credential and no key stands readable in any table; who writes there is trusted like an `admin`, and the exported audit log shows a changed one ([The database of a Control Store](#the-database-of-a-control-store)) |
| T25 | Replica that was removed, or whoever holds its key, feeding a relay that has not heard of it, Planned (M4: Multi-region) | TB-13 | A relay takes nothing from a replica that it knows as removed, whatever the age of what it knows, and keeps that over a restart; it takes no state from before its last one, and a connection ends with the certificate of its peer. Nodes check every signature and every fence themselves ([Regional relays](#regional-relays)) |

IDs are stable; component documents cite them and MUST NOT add an unauthenticated crossing. The one such crossing is that of the Kubernetes API server to the conversion webhook, TB-7, which presents no credential by default, as pack 8.4's 8093 row states. Token `Enroll` belongs to TB-5, token replica `Join` to TB-11, webhooks and Ruralz Control's Kubernetes client to TB-7, its registry client to TB-8, the relay to TB-13, Node calls to Vault and the Kubernetes API to TB-3, the leader's queries of the metrics store of external Rollout gates to TB-12, and its audit export to TB-14, as the [System overview](01-system-overview.md#trust-boundaries) boundaries and pack 8.4's 8091 and 8092 rows state.

## Transport security

Every TLS hop verifies the server certificate; no field disables it. Cleartext, where the table allows it (amending TB-1, TB-3, TB-4 and TB-12: OQ-security-and-identity-29), is a degraded state and audit finding. Per TB-4, a Node rejects with RZ-CFG-042 a State Store URL that names a host other than a loopback literal and carries neither a user name nor a password, as it does a URL whose scheme or parameters would break a rule here ([Scalability and distributed state](11-scalability-and-distributed-state.md#state-client-and-rz-sts-error-codes)).

| Hop | Protocol | Peer authentication | Planned |
|---|---|---|---|
| Client, TCP 8443 | TLS 1.3 by default; `tls.minVersion: "1.2"` allowed | Server certificate; client certificate for `auth.mtls` | |
| Client, UDP 8443 | HTTP/3, TLS 1.3 | As above | |
| Client, 8080 | Cleartext, SHOULD serve only redirects or traffic behind a TLS-terminating load balancer | Consumer credentials | |
| Device on an `mqtts` or `mqtt` listener (TB-1) | As TCP 8443 over `mqtts`; cleartext over `mqtt`, which SHOULD serve only traffic behind a TLS-terminating load balancer | Server certificate; the credential in the CONNECT, or a client certificate for `auth.mtls` ([MQTT listeners](07-multi-protocol.md#mqtt-listeners)) | Planned (M4: Event ingress) |
| `AIProvider` (TB-3) | TLS 1.2 or newer, never cleartext: a `baseUrl` that is not `https` is RZ-CFG-058 | Server verified against the system roots; `credentials`, sent only to the origin of `baseUrl` | |
| Upstream, State Store, OTLP (TB-3, TB-4, TB-12) | TLS 1.2 or newer with `Upstream.spec.tls`, an `https` URL, or `rediss://` with optional `stateStore.tls` (`stateStore.cache.tls` for the cache connection) for every State Store server, cluster node and sentinel; else cleartext | Server verified; optional client certificate; State Store credentials | |
| Upstream with `httpVersion: http3` (TB-3) | TLS 1.3 inside QUIC, never cleartext, since it needs `Upstream.spec.tls`; no 0-RTT data | As the row above | |
| `kafka`, `nats` and `mqtt` Upstreams (TB-3) | TLS 1.2 or newer with `Upstream.spec.tls`, else cleartext, which beside `messaging.credentials` may lead only to loopback addresses (RZ-CFG-037) | Server verified, and so is every further broker that a cluster names; optional client certificate; `messaging.credentials`, sent only to these brokers ([Signing in to brokers](07-multi-protocol.md#signing-in-to-brokers)) | |
| Vault, Kubernetes API (TB-3, TB-7) | TLS 1.2 or newer, never cleartext | Server verified; Vault Kubernetes auth, AppRole or a token file, chosen per Node ([Secrets](#secrets)); a service account with rights in the namespaces it reads, and on cluster-scoped `Environment` and `Cluster` objects only for Ruralz Control with `crd.controlKinds`, and on the ten CRDs only for Ruralz Control with a CRD binding and, after an uninstall, for the clean-up Job of the Helm chart ([RBAC](../operations/01-deployment-topologies.md#t4-kubernetes-with-helm-hpa-and-crds)) | |
| OCI registry (TB-8) | TLS 1.2 or newer, never cleartext | Server verified against the system roots, which `SSL_CERT_FILE` and `SSL_CERT_DIR` extend on Linux and replace on macOS and Windows ([source](https://go.dev/doc/godebug#go-127)); registry credentials, each sent only to its registry ([Signed Revisions and Plugin artifacts](#signed-revisions-and-plugin-artifacts)) | |
| Git repository (TB-7) | HTTPS over TLS 1.2 or newer, or SSH, never cleartext ([Repositories and credentials](04-control-plane-and-gitops.md#repositories-and-credentials)) | Server verified against `caFile` or the system roots, or by a host key its `knownHostsFile` lists; a token or an SSH key, sent only to that server | |
| IdP (TB-10) | TLS 1.2 or newer; `jwksUrl` and `tokenUrl`, those of `AIProvider` `credentials.oauth2` and of `messaging.credentials.oauth2` included, MUST be `https` (RZ-CFG-037) | Server verified | |
| Metrics store of external Rollout gates (TB-12) | TLS 1.2 or newer; cleartext only to a loopback address | Server verified against `metrics.prometheus.caFile` or the system roots; optional bearer token ([Process configuration](04-control-plane-and-gitops.md#process-configuration)) | |
| Metadata server (TB-10), for `auth.upstream-oauth2` `metadata-server`, `auth.upstream-sigv4` `instance-metadata` and those sources of `AIProvider` `credentials` and `messaging.credentials` | Cleartext HTTP to the host's link-local `169.254.169.254`, IMDSv2 for `instance-metadata`, only where `RURALZ_FETCH_ALLOW` holds it; not a degraded state (OQ-security-and-identity-46) | None: the address is the host's own; `metadata-server` requests carry `Metadata-Flavor: Google` | |
| Admin 9901, 9902 (TB-9) | TLS when configured | [Admin ports](#admin-ports) | |
| 8091 (TB-5) | TLS 1.3; client certificate required for every RPC except `Enroll`, which uses server-authenticated TLS with a pinned server CA and a one-time token or a projected service account token | Node certificate or token | |
| 8092 (TB-11), with the `raft` Control Store | mTLS, TLS 1.3 only, except token `Join` from a replica without a peer certificate, over server-authenticated TLS | Disjoint CAs, so a Node key cannot join Raft; `Join` redeems a one-time `admin` token over the peer CA the token pins | |
| PostgreSQL of a Control Store (TB-11) | TLS 1.2 or newer; cleartext only to a server on the same machine, at a loopback address or a Unix socket | Server verified, its host name included, against `sslrootcert` of the connection string or the system roots; the user and the password of that string, or its client certificate ([Control Store in PostgreSQL](04-control-plane-and-gitops.md#control-store-in-postgresql)) | Planned (M4: Multi-region) |
| 8093 (TB-7) | TLS 1.3 only | Server certificate of the server CA, which the CRDs name; no client credential, since the API server presents none by default | |
| 8092 from a regional Ruralz Control (TB-13) | mTLS, TLS 1.3 only | Peer certificates both ways. The relay's has the role `relay` and a server ID on record. The replica's chains to the peer CA, is good for a server, and names one replica that the relay does not know as removed; the relay does not compare the name that it dialed ([Regional relays](#regional-relays)) | Planned (M4: Multi-region) |
| 8090 (TB-6) | TLS 1.3 by default | Sessions or API tokens | |

TLS 1.2 suites are fixed to ECDHE with AES-GCM or ChaCha20-Poly1305. Go 1.26 enables hybrid post-quantum key exchange by default ([source](https://go.dev/doc/go1.26)). 0-RTT is off, since early data can be replayed.

### Mutual TLS

A listener requests an unverified client certificate when any of its Routes attaches `auth.mtls`, and an `mqtts` listener, Planned (M4: Event ingress), when its `mqtt.authentication` names such a Policy. A Hot Reload changing this mode sends GOAWAY, closes idle connections and sets `Connection: close` on busy HTTP/1.1 ones; an `auth.mtls` Route reached over a connection that requested none, coalesced HTTP/2 or HTTP/3 and cleartext included, returns 421. The Filter verifies the chain against its own anchors, caching per connection, Policy and snapshot while the chain stays valid, so a CA removed by a swap or a rotation stops matching at once and a certificate that expires on an open connection is refused. Values such as `source.clientCertSubject` stay null unless the Route's own `auth.mtls` verified them ([fields](#basic-and-mtls-schemas)).

### Certificate rotation

Listener and upstream certificates from `file` or `kubernetes` rotate by watch without a Rollout, keeping the last value on failure (`ruralz_config_secret_rotation_failures_total`). Enrollment certificates (30 days, target) and Ruralz Control certificates renew at two thirds; signing keys arrive in a root-signed `TrustUpdate` before use ([Control plane and GitOps](04-control-plane-and-gitops.md#revision-signing-and-verification)).

A rotated `caCertificate`, `clientCertificate` or `clientKey` of an Upstream reaches new connections alone: an open one keeps the certificates that both sides checked in its handshake. The client of a message broker keeps its connections for good, so for a `kafka`, `nats` or `mqtt` Upstream each of the three opens a new one beside the old one, as a rotated secret of `messaging.credentials` does ([Signing in to brokers](07-multi-protocol.md#signing-in-to-brokers)). A client certificate and its key that rotate one after the other count once, when they fit each other.

### HTTP/3

HTTP/3 uses `http3: true` on an `https` listener with the same certificates, client-certificate rule, `hostnames` and Policies, always over TLS 1.3 ([Listeners and protocols](03-data-plane.md#listeners-and-protocols)). A Node takes no 0-RTT data from clients and sends none to Upstreams, so no request is replayed. A QUIC handshake takes the connection slots of its client before the client's address is proven; from 64 handshakes under way on (target) a client has to prove it first, with a Retry ([Bounded resources](03-data-plane.md#bounded-resources)).

A Node in FIPS 140-3 mode refuses `http3: true` on a listener and `httpVersion: http3` on an Upstream with RZ-CFG-040, because quic-go skips FIPS enforcement for Initial packet protection and the Retry integrity tag ([source](https://github.com/quic-go/quic-go/blob/master/FIPS140.md)).

### FIPS build

The FIPS build, Planned (M5), is the same source built with `GOFIPS140` as separate artifacts ([Tech stack and libraries](../engineering/01-tech-stack-and-libraries.md#fips-build), [ADR-0001](../adr/0001-implementation-language-go.md)): `GOFIPS140=v1.0.0` (CMVP #5247) until v1.26.0 leaves "Pending Review", with `GODEBUG=fips140=on`, never `only` ([source](https://go.dev/doc/security/fips140)). HTTP/3 and hybrid key exchange are off, only approved `alg` values register, and Plugins get cryptography only through a crypto Host Function Capability, since FIPS mode does not cover Wasm. P1 and [ADR-0002](../adr/0002-apache-2-license-no-feature-gating.md) apply: same license and features.

## Authentication

Client authentication runs in `onRequestHeaders`, Filter class `auth`. The four client types share slot `auth`, are `failureMode: closed` only and never call the State Store. Two runtime rules close skip paths:

1. If `when` skips every client authentication Policy in a Route's chain, an auth-class Policy that runs in a request Phase, the request fails with 401 RZ-AUTH-001, so a public path uses `excludePolicies` (proposed to Configuration model and Data plane). [JWT signing](#jwt-signing), auth-class in `onResponse` only, authenticates no client and takes no part.
2. A second successful authentication on a request, whether or not either bound a Consumer, fails with 401 RZ-AUTH-002.

A `when` that errors makes a closed Policy run ([Configuration model](02-configuration-model.md#cel-expressions-and-allowed-places)); auth `when` conditions SHOULD NOT read values an Upstream may reinterpret, such as `X-HTTP-Method-Override`.

| Type | Verification | Consumer binding | Planned |
|---|---|---|---|
| `auth.jwt` | Signature with keys from each issuer's `jwksUrl`; `iss`, `aud`, required `exp`, `nbf` | `credentials.jwt` by issuer plus `subject` or `claims` | |
| `auth.api-key` | SHA-256 of the key in `config.header`, looked up by digest; a missing or empty value is RZ-AUTH-001 | `credentials.apiKeys` | |
| `auth.basic` | PBKDF2 behind the [throttle](#pre-authentication-throttling) | `credentials.basic` by username ([proposed](#basic-and-mtls-schemas)) | |
| `auth.mtls` | Chain to `config.caCertificate`, `config.subjects`, `config.crl` | Optional `credentials.certificates` by subject or URI SAN ([proposed](#basic-and-mtls-schemas)) | |

On an `mqtt` or `mqtts` listener, Planned (M4: Event ingress), the four types decide on a connection, once, when a device opens it ([Credentials of a device](#credentials-of-a-device)). A `when` that skips the Policy refuses the connection, by rule 1. The messages of the connection have the identity that it found, and prove nothing again ([MQTT listeners](07-multi-protocol.md#mqtt-listeners)).

### JWT and OIDC

- The token's `iss` selects exactly one `config.issuers[]` entry, which MUST set `audiences` and an `https` `jwksUrl`; a JWKS fetch follows at most 3 `https` redirects (target).
- When compiling a Revision, Nodes prefetch issuers, 16 at once, within 5 s (target), reuse unchanged issuers' keys and activate even if a fetch fails.
- Keys live for `max-age` clamped to 5 minutes to 6 hours, or 1 hour when absent or `no-cache` (target), refresh at half-life and, after failed refreshes, serve degraded until expiry (TB-10), then RZ-AUTH-006; a document without a usable key is a failed fetch. A failed fetch is retried after 30 s (target), or no earlier than its response's `Retry-After`, which defers a fetch at most 6 hours (target).
- An unknown `kid` fails with RZ-AUTH-005 and, like an issuer without usable keys, triggers at most one refresh per issuer per 30 s (target), honoring `Retry-After`; a `kid` [revocation](#revocation) entry evicts a leaked key and blocks reloading it until the entry is removed.
- A token without a `kid` tries every key of its algorithm's family in the issuer's set, in document order, and the first key that verifies wins, so a token costs at most 256 verifications (target); no key of that family is RZ-AUTH-005, as for an unknown `kid`, and no key that verifies is RZ-AUTH-002.
- Every 401 of the Policy carries the challenge `Bearer realm="ruralz"`, also one that its `failureMode` makes and the one of a Route whose `when` skips it. `config.challenge` adds what an OAuth 2.0 client needs that has to get a token first, each as a quoted string: `resource_metadata`, the URL of the document that names the authorization servers ([source](https://www.rfc-editor.org/rfc/rfc9728.html#section-5.1)), and `scope`, the scopes to ask for ([source](https://www.rfc-editor.org/rfc/rfc6750.html#section-3)). The Node does not serve that document itself: a Route does ([example](06-ai-llm-gateway.md#mcp-and-a2a-example-bundles)).
- jwx v4.5.0 or newer fixes GHSA-4cf7-xm37-g63h ([source](https://github.com/lestrrat-go/jwx/releases/tag/v4.5.0)). go-oidc, with go-jose/v4 ([source](https://github.com/coreos/go-oidc/blob/v3/go.mod)), stays in Ruralz Control.

M1 fixes these `auth.jwt` defaults instead of adding fields:

| Default | M1 value |
|---|---|
| Algorithms | RS256, PS256, ES256 or EdDSA, so HS256 is rejected; any other `alg`, or a `crit` header, is RZ-AUTH-002; `jku`, `x5u`, `jwk` and `x5c` are ignored |
| Token | JWS compact form from `Authorization: Bearer` only, at most 16 KiB (target); no Authorization field, or another scheme, is RZ-AUTH-001; more than one field line or a malformed token is RZ-AUTH-002; decoded header and claims are bounded by four times 16 KiB |
| Clock skew | 60 s (target) on `exp` and `nbf` |
| `exp` | Required, at most 24 hours ahead (target), else RZ-AUTH-003; `iat` is not checked |
| Keys | JWKS public keys only: RSA of 2,048 bits or more, P-256 or Ed25519; at most 256 keys and 1 MiB per document (target); `use`, when present, is `sig` and `key_ops`, when present, include `verify`; a JWK naming an `alg` verifies only tokens of that `alg` (else RZ-AUTH-002); the first of two keys sharing `kid` and family wins |

*Figure 2: the authentication decision for a request.*

```mermaid
flowchart TD
    A["Request, Route fixed by header match"] --> B{"Client authentication Policy in the effective chain?"}
    B -- "no" --> AN["Anonymous: consumer and auth null"]
    B -- "yes" --> W{"Does any run after its when condition?"}
    W -- "none runs" --> R1["401 RZ-AUTH-001"]
    W -- "yes, or when errors" --> C{"Credential present?"}
    C -- "no" --> R1
    C -- "yes" --> D{"Can the Filter decide?"}
    D -- "unknown kid" --> R5["401 RZ-AUTH-005, one refresh scheduled"]
    D -- "no usable keys" --> R6["401 RZ-AUTH-006, failureMode closed"]
    D -- "auth.basic, not in success cache" --> L{"Username bucket and hash queue admit it?"}
    L -- "no, at once or after bounded wait" --> R7["429 RZ-AUTH-007, no hash computed"]
    L -- "yes" --> E{"Signature, hash or chain valid?"}
    D -- "yes" --> E
    E -- "no" --> R2["401 RZ-AUTH-002 or 003"]
    E -- "yes" --> F{"On the revocation list?"}
    F -- "yes" --> R4["401 RZ-AUTH-004"]
    F -- "no" --> G{"Matching Consumer?"}
    G -- "yes, first binding" --> H["consumer and auth set"]
    G -- "no, API key or basic; or a second binding" --> R2
    G -- "no, JWT or mTLS" --> J["auth set, consumer null"]
    AN --> Z["authz Policies in class order"]
    H --> Z
    J --> Z
    Z -- "any deny" --> R3["403 RZ-AUTH-010 to 016"]
    Z -- "all allow" --> OK["Admission and later classes"]
```

### Basic and mTLS schemas

Per pack section 3, this document authors these schemas, registered in the [Configuration model](02-configuration-model.md#registered-from-feature-documents).

| Type or kind | Field | Shape and rule |
|---|---|---|
| `auth.basic` | `config` | No fields; reads `Authorization: Basic`: no field or another scheme is RZ-AUTH-001, a malformed Basic value RZ-AUTH-002 |
| `auth.mtls` | `config.caCertificate` | Required `SecretValue`: PEM bundle of the client CAs this Policy trusts, rotated by watch like listener certificates |
| `auth.mtls` | `config.subjects` | Optional `set`; each rule holds exactly one of `subject` (RFC 4514 name, exact: RDNs last to first; short names CN, L, ST, O, OU, C, STREET, DC, UID; any other type as `<dotted OID>=#<lower-case hex of the BER value>`) or `uriSan` (exact, for example a SPIFFE ID), a non-empty string; a rule with both, neither or an empty value is RZ-CFG-005 at stage F. An empty set admits any verified leaf; a leaf matching no rule is RZ-AUTH-002 |
| `auth.mtls` | `config.crl` | Optional `SecretValue`: PEM CRLs for those CAs, each signed by a `config.caCertificate` certificate (else RZ-CFG-026, or a failed rotation that keeps the last value), watched; a listed serial revokes the leaf or intermediate that CA issued, RZ-AUTH-004. Past `nextUpdate`, the last CRL stays enforced and the Node reports a degraded state |
| `Consumer` | `credentials.basic` | `map` keyed by `username`; each entry holds `hash` and `iterations` |
| `Consumer` | `credentials.basic[].hash` | `pbkdf2-sha256:<salt>:<key>`, base64url of a 16-byte random salt and a 32-byte PBKDF2-HMAC-SHA-256 key; T19 applies as to key hashes |
| `Consumer` | `credentials.basic[].iterations` | 600,000 to 1,000,000, default 600,000 (target); outside that range is RZ-CFG-036 |
| `Consumer` | `credentials.certificates` | `map` keyed by `name`; each entry holds exactly one of `subject` or `uriSan`, matched exactly against a leaf `auth.mtls` verified |

A leaf MUST carry the `clientAuth` extended key usage. A leaf matching no Consumer sets `auth` and leaves `consumer` null, as for JWT. A `username`, `subject` or `uriSan` declared by two Consumers is RZ-CFG-035, so each credential binds at most one Consumer.

### Accepting more than one credential type

A Route accepts several credential types through distinct slots with complementary `when` conditions (OQ-configuration-model-13). The Route MUST exclude any Gateway slot-`auth` Policy, so the pattern fails where that Policy is `overridable: false`; if a `when` errors, both run and rule 2 applies. `auth.basic` and `auth.api-key` strip their field whatever the decision, so a later Policy reading the same field answers RZ-AUTH-001.

```yaml
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: auth-either-apikey}
spec:
  type: auth.api-key
  slot: auth-apikey                 # explicit slot, so it does not replace the JWT Policy
  when: '"x-api-key" in request.headers'
  config: {header: x-api-key}
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: auth-either-jwt}
spec:
  type: auth.jwt
  slot: auth-jwt
  when: '!("x-api-key" in request.headers)'   # exactly one of the two runs
  config:
    issuers:
      - issuer: https://auth.shop.example
        jwksUrl: https://auth.shop.example/.well-known/jwks.json
        audiences: [shop-api]
---
apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: partner-orders}
spec:
  match: {hosts: ["api.shop.example"], path: {prefix: "/v1/partner/"}}
  policies: [{name: auth-either-apikey}, {name: auth-either-jwt}]
  excludePolicies: [{name: jwt-default}]    # the Gateway slot-auth Policy would otherwise stack
  upstreams: [{name: orders}]
```

### Credentials of a page that opens a WebSocket

The script of a page cannot set a header field on a WebSocket, so it has no `Authorization` to send. It can send its credential as one more subprotocol instead ([source](https://websockets.spec.whatwg.org/#dom-websocket-websocket)):

```js
new WebSocket("wss://api.shop.example/v1/live", ["chat.v2", "ruralz.credential." + base64url(token)]);
```

- **The value** is base64url, without padding, of what the Policy reads: the token for `auth.jwt`, the key for `auth.api-key`, and `<username>:<password>` for `auth.basic`.
- **When it counts.** On a WebSocket handshake that has nothing in the field where the Policy looks, `Authorization` or `config.header`. The Policy then decides on it as on that field, by the same rules, limits and codes. Beside a field it is not read.
- **It stays here.** The Node takes every such entry out of `Sec-WebSocket-Protocol` before it matches the Route, in any case of the prefix, and out of any other request that has one. So no `match.when`, Policy, Plugin, log, `/tap` event or Upstream sees it, whichever Policy runs, and no 101 names it.
- **Refusals.** Two such entries, one without a value and one that is not base64url are 401 RZ-AUTH-002 where a Policy would read them.
- **One more subprotocol.** A browser ends a connection whose 101 names none of the subprotocols that the page offered ([source](https://websockets.spec.whatwg.org/#websocket-opening-handshake)). So the page offers another one beside its credential, which the Upstream selects, or the Node on a [shared connection](07-multi-protocol.md#shared-connections) and for [GraphQL operations](07-multi-protocol.md#operations-of-a-session).
- **Other origins.** The rules for [pages of other origins](07-multi-protocol.md#pages-of-other-origins) hold as before. The entry is no credential in their sense, since a browser never adds it by itself: only a page that has it can send it.
- **Length.** It counts in `limits.maxRequestHeaderBytes` as the field does, and a token is a third longer in it.

### Credentials of a device

The CONNECT of MQTT has a user name and a password, and no header fields. On an `mqtt` or `mqtts` listener, Planned (M4: Event ingress), three types therefore read these, whatever place their `config` names for HTTP. `auth.mtls` decides on the client certificate and reads neither.

| A device sends | `auth.jwt` and `auth.api-key` | `auth.basic` |
|---|---|---|
| A password | It is the token or the key, alone, without the name of a scheme, by the same rules, limits and codes as in a field | Beside a user name it is the password, behind the same [throttle](#pre-authentication-throttling). Without one, or with an empty one, the credential is missing: RZ-AUTH-001 |
| No password, or an empty one | RZ-AUTH-001 | RZ-AUTH-001 |
| A password that is no UTF-8 | Its bytes count as they are, so a key can match, and a token never does: RZ-AUTH-002 | Its bytes count as they are |
| A user name | Nobody reads it | It is the username of `credentials.basic`, byte for byte |
| A user name with a colon | Nobody reads it | RZ-AUTH-002, before any hash. No username has a colon ([source](https://www.rfc-editor.org/rfc/rfc7617.html#section-2)), and the two never stand for another username and another password |

- **It stays here.** No `when`, log, `/tap` event, Plugin, other Policy or Upstream sees a user name or a password, neither at the sign-in nor with a message.
- **What the Node keeps.** As long as the connection is open, it knows the algorithm, the `kid` and the claims of the token, the digest of the API key, the username with the digest of its hash, or the certificate chain, and no token, key or password. By these it looks at the credential again ([What a Node enforces](#what-a-node-enforces)).
- **The Client Identifier is no credential.** It is what the device says of itself, and no sign-in checks it, so a device can give that of another one. Its messages have it in [`ruralz-client-id`](07-multi-protocol.md#mqtt-listeners), for Policies and the Upstream, and no client of HTTP can [send that field](07-multi-protocol.md#a-message-as-a-request). Who signed in is `consumer` and `auth`. A Policy that decides by the identifier MUST know that an earlier one binds it to these, such as an `authz.cel` Policy that compares it with `auth.claims.sub` or `consumer.name`.

### Upstream authentication

`auth.upstream-oauth2` obtains a token and sends `Authorization: Bearer` on every leg attempt; `config.grantType` says how. `client-credentials`, the default, runs the client credentials grant with `client_secret_basic`; `jwt-bearer`, `metadata-server` and `token-exchange` obtain Google Cloud tokens (below). A token lives for `expires_in`, or 5 minutes when absent, as for every ID token and impersonated access token, counted from sending the request. It is refreshed in the background at two thirds of its lifetime (target); a failed refresh keeps it serving and retries at two thirds of the remaining lifetime. A miss runs one single-flight fetch per Policy and Node, which each request waits for within its own deadline, and the fetch within a 2 s `timeout` (target); failure is 401 RZ-AUTH-020. Fetches of one Policy start at least 1 s apart, and a miss within that time after a failed fetch fails at once. A response must be a JSON object of at most 64 KiB with a Bearer token, or with the ID token the source issues; the metadata server's identity endpoint answers with the ID token alone.

`auth.upstream-sigv4` signs with AWS Signature Version 4 through the `aws/signer/v4` package of aws-sdk-go-v2, which only the signer of this type links ([Library catalog](../engineering/01-tech-stack-and-libraries.md#library-catalog)). It records the attempt's credentials in `onUpstreamRequest`; the Node signs every attempt at the transport-time signing hook, which runs after the last `onUpstreamRequest` Filter or Plugin and after dialect translation (pack 8.12), so the attempt's header and body transforms are signed and nothing changes a request once it is signed. Each retry is signed anew, at the Node clock's time of its own hook.

Signing replaces `Authorization`, `X-Amz-Date`, `X-Amz-Security-Token` and `X-Amz-Content-Sha256`, and signs every other header field but `User-Agent`, `X-Amzn-Trace-Id`, `Expect` and `Transfer-Encoding`, the host without a default port, and the query in its canonical form, which the request then carries. The path goes out in the form AWS SDKs send, each segment URI-encoded; Amazon S3 (`config.service: s3`) checks it as sent, every other service with its dot and empty segments resolved. The body is buffered within `limits.maxRequestBodyBytes` and its SHA-256 signed in `X-Amz-Content-Sha256`, or, with `payload: unsigned`, it streams and the field reads UNSIGNED-PAYLOAD, which only services that accept it take. Credentials the Node cannot obtain and a body it cannot hash are 401 RZ-AUTH-020 before any byte is sent.

The handshake of a [shared WebSocket connection](07-multi-protocol.md#shared-connections) is one leg attempt. Its credentials, a client certificate toward the Upstream included, stand for the sessions of all clients on it until it closes. A gRPC call is signed as it goes out, the bytes that gRPC puts before a message included, also where a transcoded request became the call ([The leg to a grpc Upstream](07-multi-protocol.md#the-leg-to-a-grpc-upstream)).

An `ai` Upstream takes no `auth.upstream-*` Policy (RZ-CFG-057): an `AIProvider` of `dialect: bedrock` signs with its own `credentials.sigv4`, through the same signer, hook and credential sources, for the service `bedrock` and always over the body. One of any other dialect may hold `credentials.oauth2`, with the `config` fields of `auth.upstream-oauth2` and its token lifetimes, refresh and fetch rules; the Node keeps one token per provider. Credentials it cannot obtain fail that candidate's attempt with RZ-AUTH-020, not the request ([Credentials and trust boundaries](06-ai-llm-gateway.md#credentials-and-trust-boundaries)). Their age and their failed fetches are in the [AI metrics](10-observability.md#ai-metrics), by `provider` instead of `policy`.

A `kafka`, `nats` or `mqtt` Upstream takes no `auth.upstream-*` Policy either (RZ-CFG-064): `messaging.credentials` signs the Node in to its brokers. Its `oauth2` and `sigv4` have the fields of these two types and their token lifetimes, refresh and fetch rules, and a credential that the Node cannot obtain keeps it from connecting ([Signing in to brokers](07-multi-protocol.md#signing-in-to-brokers)). The SASL `extensions` of this `oauth2` are its own: neither `auth.upstream-oauth2` nor the `credentials.oauth2` of an `AIProvider` has them. Each sign-in takes the newest token or keys, so a refresh opens no connection.

`config.credentials` selects the source of the credentials a Node signs with:

- **Static keys** (`static`). The Node signs with `config.accessKeyId`, `config.secretAccessKey` and an optional `config.sessionToken`, read from the Revision's secret table on every request, trimmed of surrounding white space, so a rotated value signs from the next request on. The secret access key is a `SecretValue` that binds as `local`, so it never leaves the Node; the session token is a `SecretValue` bound to the Upstreams the Policy signs for, together one destination, which receive it as `X-Amz-Security-Token`: one Policy may sign for several Upstreams, and the same token used anywhere else must name the same set ([Secret-to-destination binding](02-configuration-model.md#secret-to-destination-binding)).
- **Web identity** (`web-identity`). Keyless: the Node reads the projected token from `config.webIdentityTokenFile`, by default the EKS path `/var/run/secrets/eks.amazonaws.com/serviceaccount/token`, anew on every fetch, since the kubelet rotates it, and exchanges it, unsigned, at the regional STS endpoint of `config.region` through `AssumeRoleWithWebIdentity` for the credentials of the role `config.roleArn` names, with the session name `ruralz-` followed by its `node.id`, as EKS IAM roles for service accounts do. The endpoint is `https://sts.<region>.` followed by the domain of the region's AWS partition: `amazonaws.com`, `amazonaws.com.cn` for `cn-` regions, `amazonaws.eu` for `eusc-` regions, and the isolated partitions' own; it is verified against the system roots.
- **Instance metadata** (`instance-metadata`). Keyless: the Node obtains its instance's credentials from IMDSv2 at its link-local address, which [Secrets](#secrets) rule 6 refuses, so the source works only where `RURALZ_FETCH_ALLOW` holds that address, as for the Google metadata server: a session token from a `PUT`, the instance's IAM role, the first its security-credentials listing names, and that role's credentials, each request carrying the session token.

Each keyless credential is refreshed before it expires under the refresh and fetch rules of `auth.upstream-oauth2` above, its lifetime running from the request to the response's `Expiration`, each fetch within 2 s (target); the Node holds both types' credentials in one upstream credential registry. The token file and each STS and IMDSv2 response are capped at 64 KiB; a larger one, another status, a response without an access key ID and a session token of visible ASCII, a secret access key and an RFC 3339 `Expiration`, or IMDSv2 credentials whose `Code` is not `Success` fail the fetch, which is 401 RZ-AUTH-020, counted in `ruralz_auth_upstream_refresh_failures_total` and logged with at most an STS error code from a fixed list, never the response. Each request records the credentials' age in `ruralz_auth_upstream_token_age_seconds`. `config.credentials` is required. `config.region` must be one host name label of lower-case letters, digits and hyphens, since the STS host is built from it and every source signs for it, and each source takes only its own fields; any other config is RZ-CFG-005, reported offline. Ruralz code on `net/http` calls AWS STS and IMDSv2, so aws-sdk-go-v2 stays confined to its `aws` and `aws/signer/v4` packages. The Policy type registry serves `auth.upstream-sigv4` only in a release that builds all three sources; any other release refuses it with RZ-CFG-040.

Authored here and registered in the [Configuration model](02-configuration-model.md#registered-from-feature-documents): `auth.upstream-sigv4` requires `config.region` and `config.service`; its `config.payload` is `signed` (default) or `unsigned`; and its required `config.credentials` is `static` (with `config.accessKeyId`, `config.secretAccessKey` and an optional `config.sessionToken`), `web-identity` (with `config.roleArn` and `config.webIdentityTokenFile`) or `instance-metadata`. `auth.upstream-oauth2` adds `config.timeout`, default 2 s (target).

Also authored here and registered there: `auth.upstream-oauth2` `config.grantType` is `client-credentials` (default), `jwt-bearer` (RFC 7523), `metadata-server` or `token-exchange` (RFC 8693), and each takes its own fields beside `scopes` and `timeout`:

| `grantType` | Takes | Requires |
|---|---|---|
| `client-credentials` | `tokenUrl`, `clientId`, `clientSecret` | All three |
| `jwt-bearer` | `tokenUrl`; `config.serviceAccountKey`, a `SecretValue` holding a service-account JSON key; `audience` | `tokenUrl`, `serviceAccountKey` |
| `metadata-server` | `audience` | Nothing: it calls the metadata server's fixed address |
| `token-exchange` | `tokenUrl`, Google's Security Token Service; `config.subjectToken`, a `SecretValue`; `config.subjectTokenType`, default `urn:ietf:params:oauth:token-type:jwt`; `config.workloadIdentityProvider`, the provider's full resource name, sent as the exchange's `audience`; `config.serviceAccount`, an account to impersonate; `audience` | `tokenUrl`, `subjectToken`, `workloadIdentityProvider` |

`config.audience` requests an ID token for that audience instead of an access token for `scopes`, so the two never meet, and `token-exchange` takes it only beside `serviceAccount`, the account that issues the ID token. A field the grant type does not take, a field it requires and misses, and a break of either `audience` rule are RZ-CFG-005.

Google Cloud authentication runs `auth.upstream-oauth2` with a service-account key through `jwt-bearer`, or with one of two keyless sources. Every source yields an access token for `scopes` or an ID token for `audience` and follows the token lifetime, refresh and fetch rules above.

- **Service-account key** (`jwt-bearer`). Per fetch, the Node signs an RS256 assertion with the key, naming its `private_key_id` as `kid`: the key's `client_email` as issuer, the `tokenUrl` as audience, issued at the fetch and expiring an hour later, with the scopes, or for an ID token that email as subject and the audience as `target_audience`. Only the assertion leaves the Node. The resolver checks the key at activation and at each rotation: a value that is not a service-account JSON key holding an unencrypted RSA key of at least 2,048 bits is RZ-CFG-026.
- **Metadata server** (`metadata-server`). On Compute Engine, and on GKE with Workload Identity, the Node asks the metadata server at `http://169.254.169.254`, with `Metadata-Flavor: Google`, for a token of the service account its workload runs as: an access token for the scopes, or an ID token from its identity endpoint. The server answers in cleartext on a link-local address that [Secrets](#secrets) rule 6 refuses, so the source works only where `RURALZ_FETCH_ALLOW` holds that address: an operator's opt-in, since every Bundle the Node serves can then obtain that account's tokens. The source's client reaches that one origin over `http`, and no other.
- **Workload Identity Federation** (`token-exchange`). The Node exchanges a subject token it reads through `secretRef`, such as a projected Kubernetes service account token, at Google's Security Token Service for a federated access token (RFC 8693) whose audience is the workload identity provider. With `serviceAccount`, it presents that token to the IAM Service Account Credentials API to impersonate the account: `generateAccessToken` for the scopes, or `generateIdToken` for an ID token. `subjectToken`, like `clientSecret`, is bound to the `tokenUrl` origin ([Secret-to-destination binding](02-configuration-model.md#secret-to-destination-binding)).

Token revocation uses the signed [revocation](#revocation) list. NTLM authentication is Not planned: it authenticates a TCP connection, breaking pooling, and uses non-FIPS MD4 and HMAC-MD5 (P1).

### JWT signing

`auth.jwt-sign` signs JWTs into the buffered Upstream response with a key the Node holds, so a service hands its clients tokens without holding a signing key. It is a built-in Policy type, never a Plugin: Filter class `auth`, Phase `onResponse`, Route scope, slot its own name and `failureMode` `closed` only (pack section 10). Its key comes only through `secretRef`, never through Plugin `config`, and binds as `local`, so it never leaves the Node ([Secret-to-destination binding](02-configuration-model.md#secret-to-destination-binding)). A Policy holds exactly one mode: `config.paths` signs claims objects the Upstream response holds, and `config.claims` builds one token's claims and writes the token at `config.target`. This section authors the `config` schema, registered in the [Configuration model](02-configuration-model.md#registered-from-feature-documents).

| Field | Rule |
|---|---|
| `config.paths` | An `atomic` list of at least one body dot path ([Transform Policies](03-data-plane.md#transform-policies)), applied in order, each over the body the one before it wrote: each JSON object a path matches is replaced by a compact JWS whose claims are that object as the body holds it, members in their order and numbers verbatim. A missing path, a member name on an array, an index past an array's end and a missing or empty array for `*` sign nothing; a path through a scalar, `*` on an object and a match that is not an object are path errors |
| `config.claims` | CEL over `response` with its `body`, `consumer` and `auth` that builds the claims of one token: a map, written as JSON as a `transform.response` `config.body` writes a value ([Allowed places](02-configuration-model.md#allowed-places)) |
| `config.target` | The body dot path where the token `claims` builds is written as a JSON string, creating missing objects as a `transform.response` `set[]` entry with target `body` does; required with `claims` and refused beside `paths` (RZ-CFG-005) |
| `config.signingKey` | Required `SecretValue`: a private JWK, `kty` `RSA`, `EC` with `crv` `P-256` or `OKP` with `crv` `Ed25519`, with `d` and its public members those of its private key, its `use`, when present, `sig`, its `key_ops`, when present, holding `sign` and its `alg`, when present, `config.algorithm` (RFC 7517, RFC 7518, RFC 8037); or one unencrypted PEM private key, PKCS #8, PKCS #1 or SEC 1, text outside its blocks ignored. An RSA key has 2,048 bits or more and must sign consistently |
| `config.algorithm` | Required: `RS256` or `PS256` with an RSA key, `ES256` with a P-256 key, `EdDSA` with an Ed25519 key |
| `config.keyId` | The `kid` of every token; absent, tokens carry none |

A token is the JWS compact serialization (RFC 7515): the protected header `{"alg":...}`, with `"kid"` when `keyId` is set, the claims and the signature, each base64url without padding. PS256 uses MGF1 with SHA-256 and a salt as long as the hash, and ES256 writes R and S as 32 bytes each (RFC 7518). The claims MUST hold `exp`, a NumericDate at most 24 hours after the request's start (target), the bound `auth.jwt` accepts; claims without one, or with a later one, are refused, one that already passed is signed as it is, and the Policy adds no claim.

The Policy gates the response body ([Body buffering and limits](02-configuration-model.md#body-buffering-and-limits)) and treats it as a `transform.response` body operation does: it signs nothing on a response that cannot have content; a body is JSON when its `Content-Type` is one media type naming JSON, it has no content coding and its bytes are strict JSON; with `paths` an empty body passes, and with `claims` it starts from an empty object and takes `Content-Type: application/json`; a rewritten body is capped by `limits.maxResponseBodyBytes`, and the Node recomputes `Content-Length`, drops `Content-Encoding` and the body digests, turns a strong `ETag` weak and removes `Accept-Ranges`. Like `transform.response`, it never runs on a generated response, so no Node or Filter error carries a token, and a body no path matched keeps its bytes.

A CEL runtime error, a `claims` result that is not a map, refused claims, a path error, a 206, whose part of a body may hold claims that nobody signed, a body that is not JSON but not empty, a body over its cap and a signature that cannot be computed are cannot decide: closed, the response is replaced with 502 RZ-RT-012 before commit (pack 8.10), so no unsigned claims reach the client. A spent buffer budget stays 503 RZ-RT-004.

A Node refuses at activation, with RZ-CFG-026, a `signingKey` it cannot resolve or whose value is not a private key fitting `algorithm`: a public key, a key of another type, such as a P-256 key for RS256, an encrypted or unparsable PEM key, a JWK whose public members do not match its private key, or an RSA key below 2,048 bits. A rotation by watch signs from the next response; a rotated value the Policy refuses keeps the last key, increments `ruralz_config_secret_rotation_failures_total` and raises `secret_rotation_failed` ([Secrets](#secrets)). The Node signs with the standard library's `crypto/rsa`, `crypto/ecdsa` and `crypto/ed25519`, which the Go Cryptographic Module provides ([Tech stack](../engineering/01-tech-stack-and-libraries.md#fips-build)).

```yaml
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: session-token}
spec:
  type: auth.jwt-sign
  config:
    claims: '{"sub": consumer.name, "tier": consumer.tier, "exp": auth.claims.exp}'
    target: session.token            # written into the Upstream's JSON body
    algorithm: ES256
    keyId: edge-2026-11
    signingKey: {secretRef: {provider: file, name: /etc/ruralz/jwt/signing.jwk}}
```

### RZ-AUTH decision codes

Client messages are generic.

| Code | Status | Meaning |
|---|---|---|
| RZ-AUTH-001 | 401 | Credential missing, or every auth-class Policy skipped |
| RZ-AUTH-002 | 401 | Credential invalid, no matching Consumer, a second binding, or an auth Policy that could not decide without a code |
| RZ-AUTH-003 | 401 | Token expired, not yet valid, without or over-long `exp`, or wrong issuer or audience |
| RZ-AUTH-004 | 401 | Credential revoked |
| RZ-AUTH-005 | 401 | Unknown `kid` |
| RZ-AUTH-006 | 401 | No usable keys for the issuer |
| RZ-AUTH-007 | 429 | Authentication throttled |
| RZ-AUTH-008 | 421 | An `auth.mtls` Route was reached over a connection that requested no client certificate |
| RZ-AUTH-010 to RZ-AUTH-014 | 403 | Denied by `authz.cel`, `authz.opa`, `authz.cedar`, `authz.ip` or `authz.geoip` |
| RZ-AUTH-015 | 403 | Authorization could not decide |
| RZ-AUTH-016 | 401 or 403 | Rejected by a `plugin` Policy of class `auth` (401) or `authz` (403) |
| RZ-AUTH-020 | 401 | Upstream credential not obtained or signed (pack 8.10) |

## Authorization

Authorization runs in Filter class `authz`. Each type's slot defaults to its name, so Policies stack and all must allow; a deny returns 403, an evaluation error RZ-AUTH-015. [ADR-0019](../adr/0019-expressions-authorization-comprehension-stop.md) fixes inline CEL, pluggable OPA and Cedar engines, and no Lua.

| Engine | When to use | Cost per request | Guardrails |
|---|---|---|---|
| CEL, `authz.cel` | Short rules over claims, Consumer, Tier, method and path; the default | Compiled per Revision; under 2 µs at p99 (target) | RZ-CFG-015; runtime `CostLimit` ([source](https://github.com/cel-expr/cel-go/blob/master/cel/options.go)), which alone bounds an evaluation |
| OPA (Rego), `authz.opa` | Large or shared data-driven rule sets | Compiled per Revision; under 100 µs at p99 (hypothesis) | Deadline, a budget for the work of the built-ins, and bounds on the values of a request ([OPA and Cedar schemas](#opa-and-cedar-schemas)); only allowlisted pure built-ins, so no `http.send`; 16 MiB data per Policy (target) |
| Cedar, `authz.cedar` | Principal, action and resource models with hierarchies | In process; under 100 µs at p99 (hypothesis) | 1,000 policies and 10,000 entities per Policy, ancestor depth at most 8 (target), transitive closure precomputed per Revision; a bound on the comparisons that a request can cause ([OPA and Cedar schemas](#opa-and-cedar-schemas)); no schema validator in cedar-go ([source](https://github.com/cedar-policy/cedar-go/blob/main/README.md)) |

Identical engines compile once, by digest. A Revision-wide ceiling of 64 MiB of compiled engine memory and 50,000 entities (target), reported per snapshot, counts toward snapshot size, so peak engine memory is (K + 2) = 4 times it, 256 MiB (hypothesis) ([System overview](01-system-overview.md#compile-before-swap)); compilation counts against the 2 s compile time budget. A Policy over its engine's caps in the table, or engines over the ceiling, fail with RZ-CFG-046: in `ruralz bundle validate` for inline policies, and for an [OCI policy artifact](#opa-and-cedar-schemas) in the online stage of `ruralz bundle build`, Ruralz Control ingest and Node activation, where it is a NACK. CEL SHOULD come first; cedar-go is idle since 2026-06-01 ([source](https://github.com/cedar-policy/cedar-go)), so OPA is the fallback.

```yaml
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: authz-gold-only}
spec:
  type: authz.cel
  config:
    rule: 'consumer != null && consumer.tier == "gold"'   # Tier gate with existing fields
```

An `authz.cel` rule runs once per request: in `onRequestBody` when it reads `request.body`, which makes the body a gate, else in `onRequestHeaders`. `true` admits; `false` denies with 403 RZ-AUTH-010; a runtime error, the cost limit included, is 403 RZ-AUTH-015; each decision counts in `ruralz_auth_decisions_total`. Before a body rule runs, a decoded body over its cap is 413 RZ-RT-003 and a spent buffer budget 503 RZ-RT-004, neither a decision. An empty body and one without a JSON media type read as null. A body that has a JSON media type and is not strict JSON never does: the Route refuses a client's with 400 RZ-RT-028 before any Policy runs ([Transform Policies](03-data-plane.md#transform-policies)), and over one that an earlier Policy wrote the rule cannot decide, 403 RZ-AUTH-015. An empty `rule` is RZ-CFG-005.

### A tenant of one Region

An expression reads the Region of the Node that evaluates it as `region`, its `RURALZ_REGION` ([Variables](02-configuration-model.md#variables)). The Nodes of all Regions can therefore run one Revision and still serve a tenant in its own Region alone, wherever DNS or an old address takes its clients. Here a label of the Consumer names that Region, and the Policy is attached where the Consumer is known, beside the Policy that authenticates it:

```yaml
apiVersion: ruralz/v1beta1
kind: Consumer
metadata:
  name: tenant-initech
  labels: {home-region: eu-west-1}     # the RURALZ_REGION of the Nodes that serve it
spec:
  credentials:
    apiKeys:
      - name: primary
        hash: "sha256:91f1d509bdaccf6b925cd97105f8a65f8b9c271a4e59add9ea6f99d708ed1338"
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: authz-home-region}
spec:
  type: authz.cel
  config:
    rule: '!("home-region" in consumer.labels) || consumer.labels["home-region"] == region'
```

| Consumer | Node of that Region | Node of another Region | Node without a Region |
|---|---|---|---|
| With the label | Admitted | 403 RZ-AUTH-010 | 403 RZ-AUTH-010 |
| Without it | Admitted | Admitted | Admitted |

`region` is empty on a Node whose `RURALZ_REGION` is unset. No label equals it, so this rule refuses a tenant with a home Region there too. A rule SHOULD therefore name the Region that it admits: `region != "us-east-1"` refuses nobody on a Node without one. Where the token of a tenant has a claim for its Region, the rule is `auth.claims.region == region`. A request without a Consumer leaves the rule undecided, which refuses it too (403 RZ-AUTH-015). Authorization runs before admission, so a refused request counts in no Quota and no Rate Limit of the tenant ([Regional versus global quotas](11-scalability-and-distributed-state.md#regional-versus-global-quotas)).

### OPA and Cedar schemas

This document authors both engine schemas ([ADR-0019](../adr/0019-expressions-authorization-comprehension-stop.md)), registered in the [Configuration model](02-configuration-model.md#registered-from-feature-documents). Each engine takes its policies inline or from an OCI policy artifact: an OCI reference pinned by digest, which the online stage fetches by digest and verifies as it does Plugin artifacts, under the Plugin trust policy ([Signed Revisions and Plugin artifacts](#signed-revisions-and-plugin-artifacts)). A policy artifact has artifact type `application/vnd.ruralz.policy.v1` and one layer per Rego module, Cedar policy file or JSON document (OPA data, Cedar entities); it is pushed with any OCI client and signed as Plugins are, cosign referrers included. Under the OCI empty config, a Rego module is a layer of media type `application/vnd.ruralz.policy.rego.v1`, a Cedar policy file one of `application/vnd.ruralz.policy.cedar.v1`, and OPA data or Cedar entities one of `application/vnd.ruralz.policy.data.v1+json`, each layer's `org.opencontainers.image.title` annotation naming its file.

An `authz.opa` artifact's Rego module layers compile together, each named by its title, and its data layers follow OPA's bundle convention: a layer titled `a/b/data.json` holds a JSON object placed at `data.a.b`, one titled `data.json` an object at the root, and two layers that define one path are RZ-CFG-053. An `authz.cedar` artifact's Cedar layers form one policy set, each policy named `<title>:<index>`, and its data layers each hold a JSON array of Cedar entities, merged into one set, a uid two layers declare being RZ-CFG-053. A layer of an unknown media type or of the other engine's, and a missing, repeated or unclean title (absolute, empty segments, `.` or `..`), are RZ-CFG-054, as is an artifact without layers.

A Node fetches a policy artifact at activation, in either file mode, from the registry its reference names, as it fetches a Plugin artifact ([WASM plugin system](05-wasm-plugin-system.md#oci-artifact)): with the credentials of `RURALZ_REGISTRY_AUTH_FILE`, every connection through the egress guard and `RURALZ_FETCH_ALLOW`, since a Bundle names these registries, and within the 64 MiB and 30 s fetch limits (target). It verifies the artifact under the `plugins` policy of `RURALZ_TRUST_POLICY_FILE`, which without the file trusts nothing, and keeps it in the disposable cache `${RURALZ_DATA_DIR}/cache/oci/sha256/` ([Data plane](03-data-plane.md#durable-and-shared-state)): a cached artifact is verified again whenever it is read, every blob against its digest and its Sigstore bundles under the trust policy in force, so a restarted Node boots Last-Known-Good while the registry is down; after each activation the cache keeps only the artifacts that the active Revision, the candidate and Last-Known-Good name. A registry that does not answer is RZ-CFG-054 retried with backoff, as a missing secret is ([Sources, Last-Known-Good and Drain](03-data-plane.md#sources-last-known-good-and-drain)), while a registry that the egress guard refuses, a digest mismatch or a signature that does not pass is a deterministic RZ-CFG-054, which nothing retries. In Control mode the Node pulls it through Ruralz Control's relay instead, as it pulls Plugins ([WASM plugin system](05-wasm-plugin-system.md#oci-artifact)), and verifies it under the anchor set's Plugin trust policy ([Signed Revisions and Plugin artifacts](#signed-revisions-and-plugin-artifacts)).

A Rego module or Cedar policy that fails to compile, inline or fetched, is RZ-CFG-053: in `ruralz bundle validate` (stage J) for an inline policy, and in the online stage for a fetched one. A policy artifact that is unavailable, mismatches its digest or fails signature verification is RZ-CFG-054, in the online stage. The online stage runs in `ruralz bundle build` and `ruralz bundle validate --online`, at Ruralz Control ingest and at Node activation, where either code is a NACK.

| Type | Field | Shape and rule |
|---|---|---|
| `authz.opa` | `config.module`, `config.bundle` | Exactly one: an inline Rego module, or an OCI reference pinned by `sha256:<64 hex>` holding modules and data, verified under the Plugin trust policy |
| `authz.opa` | `config.query` | Required Rego reference into `data`, for example `data.ruralz.allow`, else RZ-CFG-005; only `true` allows, and `false`, undefined or a non-boolean is 403 RZ-AUTH-011 |
| `authz.opa` | `config.data` | Optional inline JSON object served as `data`; with `module` only |
| `authz.opa` | `config.readsBody` | Optional boolean, default `false`, with `bundle` only: the artifact's Rego, or `config.query`, reads `input.request.body` |
| `authz.cedar` | `config.policies`, `config.bundle` | Exactly one: inline Cedar policy text, or a pinned OCI reference holding policies and entities, verified as above |
| `authz.cedar` | `config.entities` | Optional inline Cedar entity JSON (`uid`, `attrs`, `parents`); with `policies` only |
| `authz.cedar` | `config.readsBody` | Optional boolean, default `false`, with `bundle` only: the artifact's policies read `context.request.body` |

Each engine decides once per request: in `onRequestBody` when it reads the request body, which makes the body a gate (413 RZ-RT-003 over its cap and 503 RZ-RT-004 for a spent buffer budget, neither a decision, as for `authz.cel`), else in `onRequestHeaders`. It reads the body as an `authz.cel` rule does: null when it is empty or has no JSON media type, and never null when it has one and is not strict JSON, which is 400 RZ-RT-028 for a client's body and 403 RZ-AUTH-015 for one an earlier Policy wrote. A rule such as `deny if input.request.body.role == "admin"` is thus never undefined over `{"role":"user","role":"admin"}`, which an Upstream may read as an admin's. Inline policies are analyzed: Rego, `config.query` included, reads the body when it refers to `input.request.body`, or to `input` or `input.request` whole or by a key computed at evaluation, which may be `body`; Cedar when a condition reads `context.request.body`, tests `context.request has body`, or uses `context` or `context.request` whole, Cedar having no computed attribute names. A `bundle`, which no offline stage can read, declares it with `readsBody`, and fetched policies that read the body without the declaration are RZ-CFG-053, since they would read nothing there.

Rego modules parse as Rego v1 and may call only the allowlisted built-ins: every built-in OPA v1.23.3 declares deterministic, except `crypto.x509.parse_and_verify_certificates` and `crypto.x509.parse_and_verify_certificates_with_options`, which verify against the current time; `crypto.parse_private_keys`, `crypto.x509.parse_keypair`, `crypto.x509.parse_rsa_private_key` and `providers.aws.sign_req`, which take key material; and `print` and `trace`, debugging output. OPA's nondeterministic built-ins, `http.send`, `io.jwt.decode_verify`, `io.jwt.encode_sign`, `io.jwt.encode_sign_raw`, `json.match_schema`, `json.verify_schema`, `net.lookup_ip_addr`, `opa.runtime`, `rand.intn`, `time.now_ns` and `uuid.rfc4122`, are out too. A module that calls another fails to compile, RZ-CFG-053, as does one defining a rule at a path its data holds. A test pins the list to the linked OPA, so an upgrade that adds a built-in fails until ADR-0019 names it:

| Built-ins | Allowed |
|---|---|
| Operators, comparison, aggregates, types and strings | `abs`, `all`, `and`, `any`, `assign`, `cast_array`, `cast_boolean`, `cast_null`, `cast_object`, `cast_set`, `cast_string`, `ceil`, `concat`, `contains`, `count`, `div`, `endswith`, `eq`, `equal`, `floor`, `format_int`, `gt`, `gte`, `indexof`, `indexof_n`, `intersection`, `is_array`, `is_boolean`, `is_null`, `is_number`, `is_object`, `is_set`, `is_string`, `lower`, `lt`, `lte`, `max`, `min`, `minus`, `mul`, `neq`, `or`, `plus`, `product`, `re_match`, `rem`, `replace`, `round`, `set_diff`, `sort`, `split`, `sprintf`, `startswith`, `substring`, `sum`, `to_number`, `trim`, `trim_left`, `trim_prefix`, `trim_right`, `trim_space`, `trim_suffix`, `type_name`, `union`, `upper`, `walk` |
| `array.*` | `array.concat`, `array.flatten`, `array.reverse`, `array.slice` |
| `base64.*` | `base64.decode`, `base64.encode`, `base64.is_valid` |
| `base64url.*` | `base64url.decode`, `base64url.encode`, `base64url.encode_no_pad` |
| `bits.*` | `bits.and`, `bits.lsh`, `bits.negate`, `bits.or`, `bits.rsh`, `bits.xor` |
| `crypto.*` | `crypto.hmac.equal`, `crypto.hmac.md5`, `crypto.hmac.sha1`, `crypto.hmac.sha256`, `crypto.hmac.sha512`, `crypto.md5`, `crypto.sha1`, `crypto.sha256`, `crypto.x509.parse_certificate_request`, `crypto.x509.parse_certificates` |
| `glob.*` | `glob.match`, `glob.quote_meta` |
| `graph.*` | `graph.reachable`, `graph.reachable_paths` |
| `graphql.*` | `graphql.is_valid`, `graphql.parse`, `graphql.parse_and_verify`, `graphql.parse_query`, `graphql.parse_schema`, `graphql.schema_is_valid` |
| `hex.*` | `hex.decode`, `hex.encode` |
| `internal.*` | `internal.member_2`, `internal.member_3`, `internal.template_string`, `internal.test_case` |
| `io.*` | `io.jwt.decode`, `io.jwt.verify_eddsa`, `io.jwt.verify_es256`, `io.jwt.verify_es384`, `io.jwt.verify_es512`, `io.jwt.verify_hs256`, `io.jwt.verify_hs384`, `io.jwt.verify_hs512`, `io.jwt.verify_ps256`, `io.jwt.verify_ps384`, `io.jwt.verify_ps512`, `io.jwt.verify_rs256`, `io.jwt.verify_rs384`, `io.jwt.verify_rs512` |
| `json.*` | `json.filter`, `json.is_valid`, `json.marshal`, `json.marshal_with_options`, `json.patch`, `json.pointer_escape`, `json.remove`, `json.unmarshal` |
| `net.*` | `net.cidr_contains`, `net.cidr_contains_matches`, `net.cidr_expand`, `net.cidr_intersects`, `net.cidr_is_valid`, `net.cidr_merge`, `net.cidr_overlap` |
| `numbers.*` | `numbers.range`, `numbers.range_step` |
| `object.*` | `object.filter`, `object.get`, `object.keys`, `object.remove`, `object.subset`, `object.union`, `object.union_n` |
| `regex.*` | `regex.find_all_string_submatch_n`, `regex.find_n`, `regex.globs_match`, `regex.is_valid`, `regex.match`, `regex.replace`, `regex.split`, `regex.template_match` |
| `rego.*` | `rego.metadata.chain`, `rego.metadata.rule`, `rego.parse_module` |
| `semver.*` | `semver.compare`, `semver.is_valid` |
| `strings.*` | `strings.any_prefix_match`, `strings.any_suffix_match`, `strings.count`, `strings.render_template`, `strings.replace_n`, `strings.reverse`, `strings.split_n` |
| `time.*` | `time.add_date`, `time.clock`, `time.date`, `time.diff`, `time.format`, `time.parse_duration_ns`, `time.parse_ns`, `time.parse_rfc3339_ns`, `time.weekday` |
| `units.*` | `units.parse`, `units.parse_bytes` |
| `uri.*` | `uri.is_valid`, `uri.parse` |
| `urlquery.*` | `urlquery.decode`, `urlquery.decode_object`, `urlquery.encode`, `urlquery.encode_object` |
| `uuid.*` | `uuid.parse` |
| `yaml.*` | `yaml.is_valid`, `yaml.marshal`, `yaml.unmarshal` |

The query is compiled once per engine and query and evaluated with strict built-in errors, so a built-in's error is an evaluation error, RZ-AUTH-015, never an undefined result. The data document is immutable, behind a lock-free read-only store. An engine's caps count its canonical content: the sources of its Rego modules or Cedar policy files and the canonical JSON of its data or entities. OPA's 16 MiB of data per Policy (target) counts that JSON; the Revision-wide estimate of compiled engine memory is that content times 4, each distinct engine counted once, and the Node reports the active snapshot's in `ruralz_config_engine_memory_bytes` and `ruralz_config_engine_entities`. Cedar entities that repeat a uid or whose parents form a cycle are RZ-CFG-053; each entity's parents are closed over its ancestors once per Revision.

Modules, data, policies and entities are fixed per Revision and count toward the caps above; no engine fetches anything at request time.

The OPA `input` is fixed to the base CEL variables as JSON: `request` (`body` only in `onRequestBody`), `source` (including `ip`), `route`, `consumer`, and `auth` with its `claims`, null where CEL is null. The Node builds only the parts of it that the modules and `config.query` refer to, which Rego cannot tell from all of it. What they refer to is known when the Policy compiles:

| Reference | What the Node builds |
|---|---|
| By constant names, such as `input.auth.claims.sub` or `input.request.headers["x-tenant"]` | That member, with all below it |
| With a key that is computed at evaluation, or an index, such as `input.request.body.lines[_].sku` | All of the value before that key, here `lines` |
| To a value as it is, such as `count(input.request.headers)` or `x := input.request` | All of that value |

So a module that uses `input` as it is, or `input[name]`, gets everything, the body included, and pays for it with each request.

Cedar requests use a fixed mapping:

- **Principal:** `Ruralz::Consumer::"<consumer.name>"`, with `tier`, when set, and `tags` as attributes, when bound; else `Ruralz::Subject::"<iss>#<sub>"` from the string `iss` and `sub` claims of a verified JWT; else `Ruralz::Anonymous::""`.
- **Action:** `Ruralz::Action::"<method>"`.
- **Resource:** `Ruralz::Path::"<normalized path>"`, whose parents are `Ruralz::Route::"<route.name>"` and its declared ancestors, so `resource in Ruralz::Route::"orders"` scopes a rule.
- **Context:** the `input` fields as a record, claims included, with `request.body` only in `onRequestBody`. JSON null is an absent attribute; an integer within int64 is a `Long`, another number a `decimal` when it has at most four fraction digits within `decimal`'s range and else a `String` of its JSON text; an array is a `Set`, an object a `Record`, and `source.ip` an `ipaddr`. The Node converts only the members that a policy names, which no policy can tell from all of them.

Ruralz adds the principal and resource entities per request, merging parents with a declared entity of the same `uid`, such as a Consumer in a group. Any policy error in the diagnostics is RZ-AUTH-015, so an erroring `forbid` never admits a request.

In `onRequestBody` each engine reads values of its own, so what the policies read of the decoded body is in memory a second time while a Policy decides. A typical API document that they read whole takes 7 to 9 times its length there with OPA and 5 to 7 times with Cedar, and any body that passes its limits at most 18 times `limits.maxRequestBodyBytes` with OPA and 28 times with Cedar (target). The Node reserves the most that the shape of the body can take from `limits.maxBufferedBytes` before it converts ([Body buffering and limits](02-configuration-model.md#body-buffering-and-limits)), and the text that a Cedar error quotes as well; without room the request gets 503 `RZ-RT-004`, and no decision is counted. What Rego makes while it runs is not reserved: the [budget of its built-ins](#work-of-the-rego-built-ins) bounds what these make, such as the parts of a text, and the engine's deadline the rest.

Neither engine can be stopped wherever it is: OPA does not look for its deadline while it converts the input, and cedar-go takes no context. Nor does the size of a request tell what its values take, since both engines find a value by its hash, and OPA computes with every digit that an exponent stands for. The Node therefore bounds, in either Phase and before the policies run, what the values that they read can take beyond going through them once. A request over a bound cannot decide, 403 RZ-AUTH-015:

| Engine | Bound (target) |
|---|---|
| OPA | A number has at most 4,300 characters once it is written out without an exponent |
| OPA | The exponents of all numbers stand for at most 524,288 digits that are not written |
| OPA | At most 64 names and texts have a hash next to that of another one; by chance, none has |
| Cedar | To make the sets of the request, and to look for values in them with `contains`, `containsAll` and `containsAny`, takes at most 524,288 comparisons, some 5 ms, or 8 for each value that the policies read where that is more |

cedar-go gives an array the sum of its elements' hashes, so an ordinary body can be over the Cedar bound too where a policy names an array of some thousand short arrays of small numbers.

#### Work of the Rego built-ins

An evaluation of Rego has a deadline of 5 ms, or of the time that the request has left where that is less (target). OPA looks for it between the steps of the evaluation, and one of these can be the call of a built-in, which goes through the values that it gets, whatever their length. So all built-ins of one evaluation share a budget as well: 524,288 steps, which take about as long as the deadline and make at most some 16 MiB (target). Each call counts what it does with its values. Once the budget is used up or the deadline is over, the evaluation ends, also in the middle of a call, and cannot decide, 403 RZ-AUTH-015.

So a module need not check the `count` of an array of the request before it sorts or sums it. It MAY do so to deny a long one by a rule of its own. One call has room for a value of about this size when nothing else uses the budget; on a slow Node the deadline can be over before that:

| Built-ins | Size of the value (target) |
|---|---|
| `count`, `contains`, `upper`, `sprintf`, `crypto.sha256`, `base64.decode` | A text of 2 MiB |
| `split`, `replace` | A text of 680 KiB |
| `regex.match`, `glob.match` | A text of 250 KiB with a simple pattern, one of 40 KiB with a pattern like that of a card number |
| `regex.find_n`, `regex.replace`, `regex.split` | A text of 50 KiB |
| `json.marshal`, `json.unmarshal` | 100 KiB of JSON |
| `yaml.unmarshal` | 12 KiB of YAML |
| `io.jwt.decode` | A token with 17 KiB of claims |
| `sum`, `max`, `min`, `in`, `array.concat` | 120,000 integers; for `sum`, 18,000 numbers with a fraction |
| `sort` | 11,000 numbers or short texts, 1,500 objects |
| `object.keys`, `object.remove`, `object.union`, `union` | 12,000 members or elements |
| `json.patch` | 900 operations |
| `graphql.is_valid` | A query of 500 fields |

The values of `data` count like those of the request. So a module SHOULD look up a name in a large object of `data` by a reference, such as `data.admins[input.auth.claims.sub]`, which takes nothing of the budget, and not search an array for it with `in`.

A regular expression or a glob that is a constant in the Rego is compiled with the Policy, before its first request. One that an evaluation puts together counts when it is compiled, by its length and by how often its parts repeat. The Node keeps those that the evaluations of a Policy used last, at most 4 MiB of them (target).

The results are those of OPA's own built-ins, within these bounds:

- A number that a built-in makes, or reads out of a text, has at most 4,300 characters once it is written out (target), like one of the request. With a longer one the evaluation cannot decide.
- An alias in a YAML text counts as much as all that stands between its anchor and the first alias of it.
- A GraphQL query or schema that a rule gives as an object, in the place of a text, has the form that `graphql.parse` gives it, and no other members. With another object the evaluation cannot decide.

What an evaluation does beside its built-ins, such as the iterations of a comprehension, is bounded by the deadline alone.

### IP filtering and GeoIP

`authz.ip` filters by CIDR on `source.ip`; `authz.geoip` by country from a local MaxMind-format database, which the Node reads with `github.com/oschwald/maxminddb-golang` ([Library catalog](../engineering/01-tech-stack-and-libraries.md#library-catalog)) from the file the process setting `RURALZ_GEOIP_DATABASE_FILE` names ([pack section 2](../_meta/foundation-pack.md#2-canonical-names)). This document authors both schemas, registered in the [Configuration model](02-configuration-model.md#registered-from-feature-documents):

| Type | Field | Shape |
|---|---|---|
| `authz.ip` | `config.allow`, `config.deny` | `set` of CIDRs; a bare address means /32 or /128, and IPv4-mapped IPv6 matches as IPv4 |
| `authz.geoip` | `config.allow`, `config.deny` | `set` of ISO 3166-1 alpha-2 codes; an address the database cannot place matches neither list |

For both, a `deny` match refuses; otherwise a non-empty `allow` refuses every address outside it, and an empty one admits. Both lists empty fails validation. Refusals are 403 RZ-AUTH-013 (`authz.ip`) or RZ-AUTH-014 (`authz.geoip`). A request without a client address fails closed with RZ-AUTH-015.

**GeoIP database.** `RURALZ_GEOIP_DATABASE_FILE` is an absolute path; a relative one refuses start, while a missing file is a failed read that the poll finding the file ends. A Node reads the file into memory at start, through the reader's `OpenBytes`, so a rewrite of the file can never change the database a request reads, and polls it as the file-mode watcher polls its source, every 1 s (target) ([Sources, Last-Known-Good and Drain](03-data-plane.md#sources-last-known-good-and-drain)): a replaced file, renamed into place or reached through a new symbolic-link target, loads at once; any other change to its size, modification time or mode loads once the next poll sees no further change; a file that changes while it loads is discarded and loaded again; and a load within 2 s (target) of the file's modification time is checked again by the next poll. A file is valid when it parses as a MaxMind DB of `ip_version` 4 or 6, its whole search tree walks without error, every `country.iso_code` is a string, and at least one is two upper-case letters, the layout of GeoIP2 and GeoLite2 Country and City databases. An address is placed in the `country.iso_code` of its network's record; an address without a record or without such a code, private and reserved ranges among them, or an IPv6 address in an IPv4-only database, cannot be placed, and an IPv4-mapped IPv6 address is placed as IPv4. A valid file replaces the database for new requests while requests in flight finish on the one they read. A file that cannot be read or is not valid keeps the last valid database serving and raises the degraded reason `geoip_database_stale` ([Degraded states](10-observability.md#degraded-states)) until a valid file loads. While a Node has no valid database, because the setting is unset or no load has succeeded, every request an `authz.geoip` Policy sees cannot decide, 403 RZ-AUTH-015, and `geoip_database_stale` is raised while such a Policy is active.

**Client address** uses two fields: `listeners[].proxyProtocol: true` requires a PROXY protocol v2 header on every connection, whose source replaces the TCP peer, and `Gateway.spec.trustedProxies` lists trusted-proxy CIDRs. Over HTTP/3 the peer of a request is the address its QUIC connection has when the request starts: a client may move a connection to another address, which QUIC validates before the connection uses it (RFC 9000 section 9). QUIC carries no PROXY protocol header, so `proxyProtocol: true` beside `http3: true` is RZ-CFG-005. `source.ip` is the peer unless the list holds it; then it is the rightmost `Forwarded` (preferred) or `X-Forwarded-For` address outside the list, from at most 16 parsed (target). A trusted proxy not managing `Forwarded` MUST remove or overwrite a client's `Forwarded` (OQ-security-and-identity-33). Forwarding headers from untrusted peers are overwritten, never appended. Behind a load balancer without either field, `source.ip` controls collapse to one key.

The forwarding fields of a trusted proxy also say which scheme and host the client used: `proto` and `host` of the `Forwarded` element that gave `source.ip`, else the first value of `X-Forwarded-Proto` and of `X-Forwarded-Host`. They decide which pages are of the Node's own origin where a `cors` Policy or the Node itself judges a WebSocket handshake ([Pages of other origins](07-multi-protocol.md#pages-of-other-origins)), and a tool call of an `ai.mcp` Policy carries the scheme on in `X-Forwarded-Proto` ([Internal requests](03-data-plane.md#upstream-layer)).

The request of a [message](07-multi-protocol.md#a-message-as-a-request), Planned (M4: Event ingress), takes no forwarding field from the message, since anybody who may write to the topic could have set it. `source.ip` of a device's message is the peer of its connection, with the address that `proxyProtocol` gives, and `trustedProxies` changes nothing in it. Toward the Upstream `X-Forwarded-For` has this address and `X-Forwarded-Proto` is `mqtt` or `mqtts`; there is no `X-Forwarded-Host`, since a device asks for no host. The message of an event source came from no client, so its request has none of these fields. One that a Policy of the Route has written goes no further either, and one of an Upstream-scope Policy does, as on every request.

## Consumers and tiers

A `Consumer` is a Bundle caller identity with credentials, a Tier, Quotas and tags ([Configuration model](02-configuration-model.md#consumer)); authentication binds at most one, readable as `consumer`.

| Rule | Statement |
|---|---|
| Binding | API keys by digest; JWTs by issuer plus `subject` or `claims`; OAuth clients by `client_id`, else `azp`, when `iss` is in that Consumer's `credentials.jwt`, so `oauthClients` without `credentials.jwt` is RZ-CFG-005; two matching Consumers are 401 RZ-AUTH-002 |
| Keys | SHA-256 digests only; `secretRef`-held keys are hashed at load and rejected under 22 base64url characters, with RZ-CFG-026 until OQ-security-and-identity-23 names a code. Keys SHOULD carry 128 random bits; OCI registries holding Revisions MUST be private |
| Tier | A label Policies read; it grants nothing |
| Upstream identity | An Upstream `headers` Policy `set` overwrites client identity headers. An Upstream in WebSocket multiplexer mode learns of the client only in the `open` envelope, which the Node alone writes ([Envelope format](07-multi-protocol.md#envelope-format)) |
| Cache partitioning | Authenticated Routes key `cache` and `ai.semantic-cache` entries by principal, so entries grow with principals (hypothesis); sharing needs a field (OQ-security-and-identity-25). The principal is the bound Consumer's name, else `jwt:<iss>#<sub>` for a non-empty string `sub`, else `mtls:<subject>` (RFC 4514) for a non-empty subject. Without one, an authenticated request bypasses `cache` unless `config.key` replaces the principal (OQ-security-and-identity-32) |

```yaml
apiVersion: ruralz/v1beta1
kind: Consumer
metadata: {name: partner-beta}
spec:
  tier: gold
  credentials:
    apiKeys:                         # rotation: two named keys during an overlap window
      - name: primary-2026-09
        hash: "sha256:7f1ea8dd39cc46903ce1e949d43efd9ba5b94b40e98a0583688a2f934dd88058"
      - name: primary-2026-06        # removed after the overlap window
        secretRef: {provider: kubernetes, name: beta-keys, key: previous}
```

Every key change is a Revision; urgent removal uses [Revocation](#revocation). The Bundle is the only Consumer source (OQ-configuration-model-17).

## Secrets

`secretRef` is the only way a secret enters Ruralz: a literal in a `SecretValue` field is RZ-CFG-012. Providers are `env` (rotation needs a restart), `file` (preferred on Kubernetes), `kubernetes` (`get` and `watch` in the Node's namespace, limited by `resourceNames`) and `vault`. A `kubernetes` or `vault` reference names a key of one secret and is not a well-formed reference without `key` (RZ-CFG-012). The Node reads each remote secret once per Revision, and every reference to it takes its key's value from that one read, so the username and password of a dynamic Vault secret always pair; while the active Revision references the secret the Node follows it, applying each new state as Figure 3 shows. Each request to the Kubernetes API or Vault, a watch excepted, ends within 5 s (target), each response body is capped at 4 MiB, and a failed read is tried again after a delay doubling from 500 ms to 10 s.

With `kubernetes` the Node reads the Secrets of its own namespace, its service account's, through client-go on the in-cluster configuration: the API server is verified against the service account's CA bundle and the Node authenticates with its projected token, which client-go reads again as the kubelet rotates it. The Node gets one Secret by name, then watches that one name from the read's resourceVersion through the field selector `metadata.name`, and never lists, so a Role granting `get` and `watch` limited by `resourceNames` is enough. A watch the server ends is opened again from the last resourceVersion seen, and one whose resourceVersion expired reads the Secret again first. A deleted Secret, a removed key or a refused value keeps the last value. A Node outside a Pod has no `kubernetes` provider, and each such reference is RZ-CFG-026.

Each Node authenticates to Vault by the method its process configuration chooses: Kubernetes auth, AppRole, or a token file that a Vault Agent sink writes. With Kubernetes auth or AppRole the Node logs in itself, presenting the Pod's service account token or the role ID and secret ID files, read anew at each login, and renews its token at two thirds of its TTL; a token that cannot be renewed, or whose renewal grants less than asked, is replaced by a new login at that point. With a token file it reads the file the agent rewrites before each request and looks each new token up for its lifetime; the agent renews it. A request Vault refuses with 403 logs in again, or reads the token file again, and is sent once more. The Node calls Vault's HTTP API through Ruralz's own client on `net/http`, linking no Vault SDK, over TLS 1.2 or newer, and follows no redirect, which would send its token to another address.

A `vault` reference's `name` is the API path after `/v1/`, as `vault read` takes it, such as `secret/data/app` for KV version 2 or `database/creds/app` for a dynamic secret, under a `RURALZ_VAULT_ALLOWED_PREFIXES` prefix (rule 5); a response whose `data` holds a `data` and a `metadata` object is KV version 2, and the fields are those of `data.data`, else of `data`. Only string fields are values, as a `file` reference's JSON member must be a string, and a KV version 2 secret whose current version is deleted or destroyed fails. The Node renews a renewable lease at two thirds of its duration, asking for the same duration again; once Vault grants less, or for a lease that is not renewable, it reads the secret again at two thirds of what is left, which gives new credentials. A secret without a lease, such as a KV one, is read again every 5 minutes (target), Vault Agent's default. A lease belongs to the token that read it, so a lease whose token ends first is read again at two thirds of the time the token has left. These process settings configure the client, and every file they name lies outside `RURALZ_SECRET_ROOT` (rule 5):

| Setting | Holds | Method |
|---|---|---|
| `RURALZ_VAULT_ADDR` | Vault's address, an `https` URL | Every method |
| `RURALZ_VAULT_ALLOWED_PREFIXES` | The API path prefixes `vault` references may read, comma-separated, each matched whole segments at a time; required | Every method |
| `RURALZ_VAULT_CA_FILE` | An optional CA bundle | Every method |
| `RURALZ_VAULT_AUTH` | The method: `kubernetes`, `approle` or `token` | Every method |
| `RURALZ_VAULT_AUTH_PATH` | The method's mount, by default the method's name | Every method |
| `RURALZ_VAULT_ROLE` | The role the Node logs in to, presenting the Pod's service account token | `kubernetes` |
| `RURALZ_VAULT_ROLE_ID_FILE`, `RURALZ_VAULT_SECRET_ID_FILE` | The AppRole role ID and secret ID | `approle` |
| `RURALZ_VAULT_TOKEN_FILE` | The token the Vault Agent sink writes | `token` |

A `RURALZ_VAULT_*` setting without `RURALZ_VAULT_ADDR`, an address that is not an `https` URL, a missing `RURALZ_VAULT_ALLOWED_PREFIXES` or an entry of it that is empty or has an empty, `.`, `..`, `auth`, `sys`, `identity` or `cubbyhole` segment, a missing or unknown method, a setting the method requires and lacks or does not take, a mount with an empty, `.` or `..` segment, and a CA bundle without a PEM certificate refuse start; the CA bundle is read at start. Without `RURALZ_VAULT_ADDR` the Node has no `vault` provider, and each such reference is RZ-CFG-026.

Components MUST follow rules 1 to 9.

1. Only Nodes resolve Bundle secrets; Ruralz Control and the CLI see references. One command differs: `ruralz ai calibrate` resolves the `credentials` of the `AIProvider`s it measures in the operator's own environment, under rules 2, 5, 6 and 8 ([AI verbs in detail](../reference/01-cli-and-api-surface.md#ai-verbs-in-detail)). It has no `kubernetes` provider, signs nothing with `sigv4` and writes no value to disk.
2. Resolved values never appear in a Revision, diff, Last-Known-Good, `/config/dump`, log, trace, metric label or `/tap`, which also redacts credential headers.
3. An unresolvable reference is RZ-CFG-026: the Node rejects the Revision (a NACK in Control mode) and keeps its active one.
4. After a cold start, `/readyz` waits for every reference, so TLS keys and the State Store URL SHOULD use `file` or `env`. Nodes persist no resolved secret (OQ-configuration-model-15), and cloud secret managers are reached through `vault` (OQ-configuration-model-5).
5. A `file` reference resolves only when its path, before and after resolving symlinks, lies under `RURALZ_SECRET_ROOT`, default `/etc/ruralz`, `env` only for `RURALZ_STATE_STORE_URL` and `RURALZ_SECRET_*`, and `vault` only under a `RURALZ_VAULT_ALLOWED_PREFIXES` prefix and never with an `auth`, `sys`, `identity` or `cubbyhole` segment, which names Vault's own mounts, holding the Node's token and Vault's configuration, wherever a Vault Enterprise namespace prefix puts them; a violation is RZ-CFG-026, as is, on Unix, a `file` secret writable by group or others, whatever its owner. A Node refuses to start if the root contains `${RURALZ_DATA_DIR}`, `RURALZ_ADMIN_TLS_DIR`, an admin token file, the `RURALZ_ENROLLMENT_TOKEN_FILE` file, the `RURALZ_REGISTRY_AUTH_FILE` file, the MAC key file or a file a `RURALZ_VAULT_*` setting names, so no `secretRef` reads the Node's own credentials.
6. Every Node connection for the Bundle (`jwksUrl`, `tokenUrl`, the metadata server and IAM Service Account Credentials API of `auth.upstream-oauth2` and the `credentials.oauth2` of an `AIProvider` or of `messaging`, AWS STS and IMDSv2 of `auth.upstream-sigv4` and the `credentials.sigv4` of either, `baseUrl`, Endpoints, discovery results, the further brokers that a message broker names) refuses 0.0.0.0/8, ::/128, 127.0.0.0/8, ::1, 169.254.0.0/16, fe80::/10 and fd00:ec2::254, IPv4-mapped and NAT64 forms included, at connect time and on each redirect hop, unless `RURALZ_FETCH_ALLOW`, comma-separated addresses and CIDRs (an unparsable entry refuses start), holds them. It never follows `https` to `http` or a `tokenUrl` redirect, and ignores proxy variables unless the list holds `env-proxy`.
7. Adding a `secretRef` or changing a secret's destination has diff impact `security`.
8. Each `secretRef` use has one static destination, and a reference with two is RZ-CFG-041 in every binary ([Secret-to-destination binding](02-configuration-model.md#secret-to-destination-binding)); the State Store dialer dials only its URL's hosts and the servers their cluster or sentinels announce, the State Store's own members, which promotions and new shards add without a Revision.
9. With `RURALZ_STATE_STORE_MAC_KEY_FILE` set (an absolute path outside the secret root to a regular file owned by the effective user or root, with no group or other permission bits, except that a process of another user may read a file root owns through its group, as the kubelet mounts a Secret under a pod's `fsGroup`; read at start), every opaque entry Nodes share through the State Store, a Response Cache entry or a Semantic Cache entry, carries an HMAC-SHA-256 tag over key, field and value; a missing or wrong tag reads as a miss. Every stored entry records whether it carries a tag, so a Node without the key reads a tagged entry as a miss too, and a Cell's keyed and key-less Nodes never serve each other's entries. The key MUST hold at least 32 bytes after one final LF or CR LF is removed; generate it as text, such as `openssl rand -hex 32`, since a binary key ending in 0x0A loses that byte. Counters carry no tag, as State Store scripts cannot compute one; a new key turns entries into misses. The same key tags the stored provider IDs that a Node returns to a caller, so a new key also refuses the IDs returned before it, and without a key such IDs are refused ([Shared provider accounts](06-ai-llm-gateway.md#shared-provider-accounts)).

   The tag also binds the time of an entry, since the State Store answers how old it is: when the response of a [Response Cache entry](11-scalability-and-distributed-state.md#response-cache-layout) arrived, or when the completion of a [Semantic Cache entry](11-scalability-and-distributed-state.md#semantic-cache-layout) ended. An entry whose store time lies more than 60 s from the bound one (target) is a miss with a rate-limited WARN, so nobody without the key makes an old answer look fresh. A Node whose clock is more than 60 s off the server's (target) serves and stores no cache entry.

   The tag of a Semantic Cache entry also binds its vector, since the State Store answers which entry is nearest and how near it is. It covers the entry's name, which is that of its vector, and, on Vector Sets, an 8-bit copy of the vector. The State Store therefore only proposes entries: the Node computes the similarity that decides a hit from what the tag covers. An entry put under another vector hits only where its own vector does, and one moved to another partition or principal is a miss with a rate-limited WARN.

*Figure 3: secret resolution through `secretRef` on activation and rotation.*

```mermaid
flowchart TD
    A["Revision verified"] --> D{"One destination per secretRef?"}
    D -- "no" --> X["RZ-CFG-041: rejected in every binary"]
    D -- "yes" --> B["Collect every secretRef"]
    B --> P{"Inside RURALZ_SECRET_ROOT or the RURALZ_SECRET_ prefix?"}
    P -- "no" --> N
    P -- "yes" --> C{"Provider"}
    C -- "env" --> E1["Read ruralzd process variable"]
    C -- "file" --> E2["Read file, start watch"]
    C -- "kubernetes" --> E3["Get Secret over verified TLS, start watch"]
    C -- "vault" --> E4["Read path over verified TLS, renew lease"]
    E1 --> R{"All resolved?"}
    E2 --> R
    E3 --> R
    E4 --> R
    R -- "no" --> N["RZ-CFG-026: reject the Revision, a NACK in Control mode"]
    R -- "yes" --> M["In-memory secret table keyed by reference"]
    M --> S["Atomic snapshot swap, readiness can pass"]
    W["Watch or lease event"] --> V{"New value valid?"}
    V -- "yes" --> M
    V -- "no" --> K["Keep last value, rotation failure metric"]
```

## Request hardening

These controls are always on ([System overview](01-system-overview.md#design-principles)); [Data plane](03-data-plane.md) owns parsing.

| Concern | Control |
|---|---|
| Oversized requests | RZ-RT-002 over `limits.maxRequestHeaderBytes`, counted as RFC 9113's field-list size for every protocol, the request target included ([Data plane](03-data-plane.md#listeners-and-protocols)); RZ-RT-003 over `maxRequestBodyBytes`, counted decoded, also when a streamed body passes it while an attempt sends it |
| Header floods | 256 field lines (target), RZ-RT-002, counted after the parse `maxRequestHeaderBytes` bounds, pseudo-header fields excluded and a joined `Cookie` as one; past 500 header values, the default of its `Server.MaxHeaderValueCount`, `net/http` stops the parse with a plain 431 ([source](https://go.dev/doc/go1.27)) (OQ-security-and-identity-20) |
| Slow clients | Header-read and idle timeouts (OQ-security-and-identity-17); bounds of what the Node and the kernel hold for a client that takes nothing, or that sends what nobody reads ([Bounded resources](03-data-plane.md#bounded-resources)) |
| Request smuggling | Conflicting framing never forwarded, 400 RZ-RT-017 when the handler detects it ([Data plane](03-data-plane.md#listeners-and-protocols)); hop-by-hop headers removed |
| Forged fields of a message | `ruralz-topic`, `ruralz-client-id` and the other fields that the Node writes into the request of a message leave every other request before routing, from the header section and the trailer section ([A message as a request](07-multi-protocol.md#a-message-as-a-request)) |
| Values that an authorization engine would take long for | 403 RZ-AUTH-015, before OPA or Cedar computes with them, or once the built-ins of a Rego policy have used up their budget ([OPA and Cedar schemas](#opa-and-cedar-schemas)) |
| Path confusion | One normalized path for Router, CEL, `authz.*` and upstream; only a later `transform.request` `set[]` entry with target `path` rewrites it, under the same hardening, a result it refuses being the Policy's cannot decide ([Transform Policies](03-data-plane.md#transform-policies)). `%00`, raw or encoded backslashes and other encoded control bytes are 400 RZ-RT-017; `net/http` refuses a raw control byte or an invalid escape before any handler, with a plain 400 on HTTP/1.1 and `RST_STREAM` `PROTOCOL_ERROR` on HTTP/2 ([Data plane](03-data-plane.md#router)) |
| Credential forwarding | `auth.api-key` and `auth.basic` strip their credential; `auth.jwt` forwards it, but not one that came [as a subprotocol](#credentials-of-a-page-that-opens-a-websocket) |
| Credentials of a tool call | The request the Node makes for a tool of an `ai.mcp` Policy carries the caller's `Authorization` and `auth.api-key` field for the target Route's Policies alone, and no leg of it sends them, whatever those Policies are, `auth.jwt` included: an MCP server must not pass the token it received through to an upstream API ([source](https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization/security-considerations)). A field a Policy writes itself goes out ([MCP Server](06-ai-llm-gateway.md#mcp-server)) |
| gRPC | The auth Policies decide on the header section, before the Node reads or decompresses a byte of a message and before the client learns whether a method exists ([Libraries and pass-through](07-multi-protocol.md#libraries-and-pass-through)) |
| Browser protections | `cors`; security headers in a non-overridable Gateway `headers` Policy |

### Pre-authentication throttling

Rate Limits run after `auth` and never see failed attempts, so a throttle, local to each Node, covers `auth.basic` verifications that miss the success cache; API keys rely on entropy.

| Element | Rule |
|---|---|
| Success cache | Keyed by HMAC-SHA-256 of username and password under a per-process key; each entry records the Consumer credential digest it matched. An entry lasts 60 s after its last hit and at most 15 minutes from verification, less a jitter of up to 20%, fixed per username and password within a process (target); 64 shards, 10,000 entries per Node (target). A hit skips throttle and hash |
| Cache on change | A hit still passes the [revocation](#revocation) check (Figure 2, E to F), so a revocation advance evicts nothing. A snapshot swap evicts only entries of changed or removed credentials |
| Username bucket | One per presented username, declared or not, keyed by HMAC-SHA-256 of the username under that key, in one 64-shard LRU of 100,000 (target); burst 10, refill 1 per second (target). A bucket is created only after the hash queue admits an attempt, at most 100 per second per Node with a burst of 100 (target) |
| Undeclared usernames | The same bucket rules, plus a dummy hash at the default iteration count through the same queue, so neither timing nor status reveals whether a username exists |
| Hash queue | max(1, `GOMAXPROCS`/4) slots, which cap the Node's hash rate; 4 × slots waiters, 1 s deadline (target) |
| Delay | An empty bucket holds at most 2 waiters, 1,024 per Node, for up to 2 s (target) |
| Refusal | Hash-queue overflow or deadline, the bucket-creation cap, delay overflow and an empty source bucket each return 429 RZ-AUTH-007 with `Retry-After` before any hash, for declared and undeclared usernames alike, counted by `cause` (queue, create, delay or source) in `ruralz_auth_basic_refusals_total`. Retry-After is the time until the refusing bucket refills, at least 1 s; a hash-queue refusal gives 1 s. A refused attempt returns the tokens it took |
| Source key | `source.ip` ([Client address](#ip-filtering-and-geoip)), IPv6 as /64, in one 64-shard LRU of 100,000 (target); 10 failures per minute (target); an empty bucket refuses uncached attempts; a successful verification counts no failure |

**Cost.** At 600,000 iterations a slot verifies 10 to 20 credentials per second (hypothesis), so hashing uses at most a quarter of the cores when `GOMAXPROCS` is 4 or more, otherwise one core.

**Capacity.** A client calling at least once per 60 s is re-verified about once per maximum age, so a Node sustains about slots × 10 to 20 × 800 distinct active `auth.basic` credentials (hypothesis): 8,000 to 16,000 on one slot, capped at the 10,000-entry cache (target), sized to one slot's rate. A client calling less often pays one hash per call. Beyond that bound, legitimate clients get RZ-AUTH-007 with no attack, so high-cardinality callers SHOULD use API keys or JWT.

**Ramp.** A restart or Zero-Downtime Upgrade starts with an empty cache and LRU, since the key is per process, so each active client needs one hash; the ramp runs at the lower of the hash rate and the bucket-creation cap. With 1,000 active clients on an 8-core Node (2 slots), it takes about 25 to 50 s (hypothesis), refusing callers beyond the queue with RZ-AUTH-007.

**Eviction.** At 100 new usernames per second, evicting a live bucket takes 1,000 s (hypothesis), 100 times its refill; an evicted bucket returns full, adding at most 10 guesses per username per 1,000 s (hypothesis).

Residuals (T1), accepted for M1: no lockout, but a flood shares the username's rate with its owner, exempt only through the success cache; spraying across usernames is bounded only by the hash queue, shown by `ruralz_auth_basic_refusals_total` ([Observability](10-observability.md)); credentials at a non-default iteration count differ in timing from the dummy hash; the capacity bound and restart ramp above.

## Revocation

Ruralz Control delivers one signed revocation list to every Node of a Cluster over the Control Stream. Nodes check it in memory and apply it outside the Revision digest, as pack 8.1 and 8.4 state. A file-mode Node reads its entries instead from the unsigned file `RURALZ_REVOCATION_FILE` names ([Revocation in file mode](#revocation-in-file-mode)).

| What is revoked | Mechanism | Propagation |
|---|---|---|
| A JWT by `jti`; a subject's older tokens; an IdP key by (issuer, `kid`), forcing a JWKS refetch; an API key hash or `auth.basic` username; a client certificate by issuer and serial (per Policy: `config.crl`) | Signed entry, REST API; an unsigned entry in `RURALZ_REVOCATION_FILE` in file mode | 5 s or less at p99 with a fresh mark (target) |
| An API key, file mode | Removed; CI and Hot Reload | No Ruralz target |
| An API key, Control mode | Removed; Rollout | 30 s or less at p95 for 100 Nodes, `all-at-once` (target) |
| An Enrollment identity | `ruralz node revoke`; a signed entry for each unexpired certificate of the Node, whose issuer is the Node CA | 5 s or less at p99 (target) |
| An operator session or token | Raft-replicated set | 1 s or less on connected replicas (target) |
| A Plugin publisher | Trust policy change; RZ-CFG-033 | Next activation |

- **Integrity.** The leader signs each entry with a monotonic sequence, and a high-water mark (sequence, Cluster, `storeEpoch`, issue time) every 10 s (target) and on each entry; followers and relays forward both unchanged. A Node acknowledges each update it took whole with an `Ack` it signs with its enrollment key, which the replica at the other end of the stream verifies. Of a regional relay the leader wants the signed `Ack` itself, so no relay can forge one. A gap, or a mark older than 30 s with clocks within 5 s (target), is the degraded state `revocation_sequence_gap`.
- **API keys.** A Revision holding a revoked hash, or declaring a revoked `auth.basic` username, reaches only Nodes reporting a covering sequence. Ruralz Control keeps the last 10 `complete` Revisions per Cluster (target) as rollback targets; once the removing Revision is `complete`, it tombstones each older target holding the hash, so a rollback or revert to one is refused with RZ-CP-023, and it collects the entry when no Node reports such a digest ([Collection](#collection-of-entries)).
- **Expiry.** A `jti` entry MUST carry the token's `exp`, capped at the maximum lifetime, and expires then; a cut-off expires after that lifetime and meanwhile refuses the subject's tokens without `iat`. Each refuses for 60 s longer, the clock skew `auth.jwt` allows.
- **Keys.** A `kid` entry never expires on its own, because a leaked key keeps minting fresh tokens. Nodes refuse to load a revoked (issuer, `kid`) from any JWKS fetch and report whether the issuer still serves it; while any Node sees it served, the Cluster is degraded and alerts. An operator MAY remove the entry; Ruralz Control collects it only after no Node has seen the key in that issuer's JWKS for the 6-hour key clamp plus the maximum lifetime, 30 hours (target). Both emit `credential.revoked`.
- **Cap.** 100,000 entries per Cluster (target), 1,000 of them reserved for `kid` entries (target), alerting at 80% (target); at the cap a new entry is refused with RZ-CP-022 and audited. Only entries that still refuse something count. Tombstoning relieves API-key entries; replacing a subject's `jti` entries with one cut-off relieves the rest, so a cut-off that outdates an entry is taken at the cap too.
- **Quorum loss.** A revoked session keeps reading until it expires, at most 8 hours (target).
- **Persistence.** A Control-mode Node persists the signed entries and high-water mark it holds under `${RURALZ_DATA_DIR}` (pack 8.11) and verifies them again when it reads them back at boot, so a restart while detached keeps enforcing them; until the Control Stream returns, the read-back mark ages into `revocation_sequence_gap`. A file-mode Node reads `RURALZ_REVOCATION_FILE` at boot.

### Revocation items

One JSON form names a revoked credential in a request to `POST /api/v1/revocations` and its answer ([API summary](04-control-plane-and-gitops.md#api-summary)), in a signed entry and in `RURALZ_REVOCATION_FILE`:

| `type` | Members | Refuses | Until |
|---|---|---|---|
| `jwt` | `issuer`, `jti`, `exp`; optional `subject`, the token's `sub` | The issuer's token with that `jti` | 60 s after `exp` |
| `subject` | `issuer`, `subject`, `cutOff` | The subject's tokens with an `iat` before `cutOff`, or without one | The maximum lifetime of 24 hours and 60 s after `cutOff` |
| `key` | `issuer`, `kid` | The key, and every token it signed | An operator removes it, or it is collected |
| `api-key` | `hash`: `sha256:` and 64 hex digits, as a Consumer holds it | The API key | It is collected |
| `basic` | `username` | The `auth.basic` user, whatever the password | It is collected |
| `certificate` | `issuer`, `serial`, `notAfter` | The client certificate | 60 s after `notAfter` |

```json
[
  {"type": "jwt", "issuer": "https://idp.example.com", "jti": "8f14e45f", "exp": "2026-09-26T13:00:00Z", "subject": "u-1842"},
  {"type": "subject", "issuer": "https://idp.example.com", "subject": "u-1842", "cutOff": "2026-09-26T12:00:00Z"},
  {"type": "key", "issuer": "https://idp.example.com", "kid": "2026-09"},
  {"type": "api-key", "hash": "sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"},
  {"type": "basic", "username": "partner-a"},
  {"type": "certificate", "issuer": "CN=Partner CA,O=Example Ltd.,C=NZ", "serial": "1a2b3c", "notAfter": "2027-03-01T00:00:00Z"}
]
```

An item holds the members of its type and no other; a text is 1 to 1,024 bytes (target) and a time is RFC 3339. In a REST request alone, a `subject` item may leave out `cutOff`, which then is the present time, and an `exp` more than 24 hours ahead is capped there. An `iat` counts whole seconds, so a token issued in the very second of the cut-off is refused too.

A certificate's `issuer` is an RFC 4514 string ([source](https://www.rfc-editor.org/rfc/rfc4514)) of its issuer's name. It matches whichever end of the name comes first, and may hold the spaces, quotes and escapes that `openssl x509 -noout -issuer` prints, so what follows `issuer=` there goes into an item as it is, escaped as a JSON string. An attribute without an RFC 4514 short name, such as `emailAddress`, is refused unless it is written as its dotted object identifier with the value in `#` and hex form, as `openssl x509 -noout -issuer -nameopt RFC2253,oid,dump_all,dump_der` prints. The `serial` is hex, in either letter case and with or without colons and leading zeros.

### The signed feed

Every sequence of a Cluster's feed holds one signed entry, so a Node can tell that it lacks none. The signed content is `cluster`, `storeEpoch`, `sequence` and `item`, which ties an entry to its Cluster and epoch; why and by whom it was added stays in Ruralz Control. Two items that only Ruralz Control writes keep the sequences whole:

- `{"type":"collected","through":N}` takes the place of an entry whose work is done, at that entry's sequence, and stands for every sequence up to N. Neighbors whose work is done share one, so a feed holds few records beside the entries that count.
- `{"type":"removed","sequence":N}` takes the next sequence and ends the entry at N, for good, on the Nodes that hold it. It follows each entry that ends though it would not expire. It is collected itself after 24 hours, or once 1,000 newer ones follow it (target); a Node that lacks one by then is sent the whole feed.

Sequences only rise, also in a Cluster deleted and defined again, after an online key rotation and in a new `storeEpoch`. A feed begins, and goes on in a new `storeEpoch`, above that epoch's time in Unix milliseconds. Whatever a Node holds of a deployment that a restore retired thus lies below the feed, and the Node is sent all of it.

When the online key or the `storeEpoch` changes, the leader signs the whole feed anew beside the one in force and then puts it in force at once, so Nodes are served a whole feed at every moment. The old key retires only once no entry or mark names it. For a full feed that is 100,000 signatures: seconds with the `local` signer, minutes with an external one (hypothesis). Each replica answers Nodes from a copy in memory, at most 64 MiB for a full feed (target).

### Collection of entries

Ruralz Control replaces an entry once its work is done, audited as `credential.revoked`:

| Entry | Collected |
|---|---|
| `jwt`, `subject`, `certificate` | A minute after it ends (target); a `jwt` entry that names its `subject` also once a cut-off of that subject refuses its token |
| `key` | After the 30 hours above, all through which Nodes could see the key: they start again when the Cluster has no connected Node, when a replica that holds Control Streams, the leader included, or a regional relay of the Cluster comes or goes, and as long as a connected Node has not acknowledged the entry for more than a minute (target) |
| `api-key` | An hour after it was added at the earliest (target), once the Cluster's last `complete` Revision does not hold the hash and no other Revision that can still reach a Node does |
| `basic` | As `api-key`, but no Revision is tombstoned for it: the entry stays while a rollback target declares the user |

The Revisions that can still reach a Node are the rollback targets without a tombstone, those recorded after the last `complete` one, those of an active Rollout, of a promotion that has not ended or that an `operator` may retry, and of a revert that began before the tombstone, and what each Node reports active or as Last-Known-Good. A Node with an unexpired certificate that has not reported since the leader's term began holds the `api-key` and `basic` entries of its Cluster back. A Revision that any Cluster of the Environment still uses is not tombstoned.

A `basic` entry refuses the user whatever the password, and lasts until no rollback target declares the user. After a leaked password, the Consumer therefore gets another username.

### What a Node enforces

A Node holds the list as an exact set behind a Bloom filter. The filter has 20 bits an entry, rounded up to a power of two, so 2^21 bits (256 KiB) at the cap, and 7 probes; fewer than 2 in 10,000 credentials that are not revoked pass it (hypothesis), and only the exact set refuses. A lookup takes no lock and allocates nothing for a credential that is not listed. A full list takes at most 16 MiB, and with what a Control-mode Node keeps to prove its sequences, 32 MiB (target). Entries end by the Node's own clock.

A Node enforces every entry that verifies, also behind a gap. It cannot show that it holds every revocation, and reports `revocation_sequence_gap`, in three cases:

1. The newest mark is older than 30 s (target), or the Node has waited that long for its first one.
2. An update left a sequence out, held an entry that does not verify, or brought only a mark that names a sequence the Node lacks. The Node sends no `Ack`, and the `revocationSeq` it reports stays before the first sequence it lacks, from which Ruralz Control sends the entries again.
3. The Node has been behind its mark for 30 s (target).

Within a `storeEpoch` a mark lowers neither the issue time nor the sequence in force: a replayed older one changes nothing, and the one in force goes on aging. A mark of a later `storeEpoch` begins the feed anew, while the entries held stay enforced until the new feed is complete; one of an earlier `storeEpoch` is refused. `revocationSeq` also falls when an anchor set drops the key that signed entries the Node holds, which stay enforced until Ruralz Control sends them signed anew.

The connection of a device, Planned (M4: Event ingress), stays signed in only as long as its Policy would still take the credential for the same Consumer. The Node looks at that again with each packet of the device, every second (target) while a message of it waits, and right before a message or its Will Message runs, without a second look at a signature or a password hash. It ends the connection ([MQTT listeners](07-multi-protocol.md#mqtt-listeners)) when

- the list has the credential: the token by its `jti`, subject and `iat` or key, the API key, the username or the certificate;
- a rotation took the credential away: the secret of the Consumer holds another API key, or the certificate chain does not stand any more under the `caCertificate` and the `crl` that `auth.mtls` has by then, for which the chain is verified once after each rotation;
- the issuer serves the key no more that signed the token, which the Node sees as it fetches the JWKS again. An issuer whose JWKS the Node cannot fetch ends no connection;
- a new Revision took it away, such as an API key that its Consumer has no more, or a username with another hash, or binds it to another Consumer.

A `key` entry takes the key out of the JWKS cache and has the Node fetch the JWKS again at once, honoring `Retry-After`. The key's tokens are refused with RZ-AUTH-004 until the key left the cache and with RZ-AUTH-005 afterwards, since they then name no key the Node holds. A JWKS whose keys are all revoked counts as a failed fetch. Once the entry ends, the Node fetches the JWKS again at once and takes the key back.

The Node appends each update, as it was signed, to `${RURALZ_DATA_DIR}/revocations.jsonl`: a header line, then one JSON object a line for each entry and mark.

```json
{"format": "ruralz.revocations.v1", "id": "01K63V5GQ9E2S7T4XN8WB0YRDM", "cluster": "prod-eu"}
{"entry": {"payload": "<base64>", "keyId": "sha256:<64 hex>", "signature": "<base64>"}}
{"mark": {"payload": "<base64>", "keyId": "sha256:<64 hex>", "signature": "<base64>"}}
```

Once the file is over 1 MiB and more than twice the size of the lines that count, the Node writes it again with those alone (target). Only the process that holds the data directory's lock writes it; the other one of a Zero-Downtime Upgrade reads what it appends, and all of it again once it knows the anchor set whose key signed a line it passed over. At boot every line is verified again with the online keys of the stored anchor set, about 5 s of one processor for a full list, spread over all of them (hypothesis); a line that does not verify is ignored, and Ruralz Control sends its entry again. While the file cannot be written, the Node enforces the entries all the same, reports `revocation_write_failed` and tries again every 10 s (target).

### Revocation in file mode

`RURALZ_REVOCATION_FILE` is an absolute path to a JSON file of entries, each an item and an optional `reason` of at most 1,024 bytes (target), a note for the file's readers. The file is unsigned, as the operator's filesystem is the trust root in file mode.

```json
{
  "entries": [
    {"item": {"type": "api-key", "hash": "sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"}, "reason": "leaked in a build log"},
    {"item": {"type": "key", "issuer": "https://idp.example.com", "kid": "2026-09"}}
  ]
}
```

- **Limits.** At most 100,000 entries and 64 MiB (target). An unknown or repeated member, an invalid item or an item only the signed feed holds makes the whole file invalid, and the Node's log names the first such entry. An entry past its end is valid and refuses nothing.
- **Changes.** The Node looks at the path every second (target), through symbolic links, so it takes up a file renamed into place and a Kubernetes volume update; a file written in place is read once a look sees no further change.
- **An invalid file.** The last valid list stays enforced, and the Node reports `revocation_file_stale` until it reads a valid one. At start there is no valid list to keep, so a missing or invalid file refuses start (exit 2) rather than accept what the file revokes.
- **Modes.** The setting holds for a Bundle directory and an `oci://` source alike. A Control-mode Node with it set refuses to start, since its revocations arrive in the signed feed.

## Plugin sandbox

Plugins are a Node's only third-party code, so the sandbox is the whole TB-2 defense ([WASM plugin system](05-wasm-plugin-system.md), [ADR-0004](../adr/0004-wasm-runtime-wazero.md), [ADR-0005](../adr/0005-plugin-abi-v1.md)).

| Control | Design |
|---|---|
| Isolation | wazero; the host is reachable only through the Host Functions of Plugin ABI v1 or those that the [proxy-wasm adapter](05-wasm-plugin-system.md#proxy-wasm-adapter) serves |
| Capabilities | Deny by default; RZ-CFG-050 for imports that request more than `Plugin.spec.capabilities`, and `RZ-PLG-006` for a call of a proxy-wasm filter beyond them |
| Credential headers | Hidden unless a separate, flagged credential Capability is granted |
| Memory | `limits.memoryBytes` held by each instance's memory allocator, which refuses a grow past it, since wazero's page limit defaults to 4 GiB ([source](https://github.com/wazero/wazero/blob/main/config.go)); `limits.maxPluginMemoryBytes` caps the Node |
| CPU time | Context deadlines, since wazero has no fuel metering ([source](https://github.com/wazero/wazero/issues/422)) |
| Supply chain | Digest-pinned `image`, Sigstore `enforce`, flagged Capability diffs |
| Failure | Traps fail the Policy (`RZ-PLG`); auth and authz classes closed only |
| Secrets and network | Keys stay in the host: a Plugin signs, verifies and computes HMACs through handle-based crypto Host Functions, so key bytes never enter guest memory, and Node-resolved secret `config` fields, for other secrets, reach only `rz_configure`, or the [start](05-wasm-plugin-system.md#start) of a proxy-wasm filter ([Host Function table](05-wasm-plugin-system.md#host-function-table)); no literal keys in `config`; no outbound calls (OQ-wasm-plugin-system-5) |

An instance serves one call at a time, shares no memory across pools and is recycled after 100,000 calls (target); Plugins MUST NOT keep request data in globals (OQ-wasm-plugin-system-18). One of a proxy-wasm filter has the contexts of many requests in its memory, which the filter itself keeps apart ([Threat model](05-wasm-plugin-system.md#threat-model)). Unpatched sandbox escapes older than 30 days stay at zero (target) (SM-13).

## Control plane security

Ruralz Control holds the keys to every Cluster, so it denies by default ([Control plane and GitOps](04-control-plane-and-gitops.md)).

### Operator identity, SSO and RBAC

Local accounts, TOTP, sessions and the seven roles follow [RBAC and SSO](04-control-plane-and-gitops.md#rbac-and-sso); OIDC and SAML SSO for Ruralz Console is Planned (M5), free. Added rules:

- Passwords are 12 to 128 characters, stored as PBKDF2-HMAC-SHA-256 with a 16-byte salt and 600,000 iterations (target); TOTP is RFC 6238 with HMAC-SHA-1, 6 digits and a 30-second step, one step of drift either way, each code accepted once, its secret sealed under the key-encryption key. Sessions, API tokens, step-up and sign-in throttling follow [API summary](04-control-plane-and-gitops.md#api-summary).
- An account's creator never learns its credentials: the account enrolls with its own password through a one-time enrollment token, and an API token carries only grants its issuer holds.
- Nobody edits their own bindings or approves their own change.
- An `admin` with step-up registers the public keys a user signs commits with, up to 16 per user (target): an SSH key in `authorized_keys` form or an ASCII-armored OpenPGP key. A key belongs to one user, is removed with them, and only proves [commit authorship](04-control-plane-and-gitops.md#commit-authorship); it opens nothing.
- `auditor` reads the audit log without write roles; `viewer` gets none.
- `ruralz bundle push` skips review, so it is off by default under `requireApproval`.

### Enrollment

Tokens, the `Enroll` lockout and certificates follow [Enrollment and mTLS](04-control-plane-and-gitops.md#enrollment-and-mtls); private keys never leave the Node, and certificates name `node.id` and the Cluster, scoping delivery. Tokens are minted per Cluster, and expired Nodes re-enroll, since a grace window extends stolen identities. Kubernetes pods enroll with a projected, audience-bound, short-lived service account token, so no standing enrollment secret sits in the cluster: the pod's `RURALZ_ENROLLMENT_TOKEN_FILE` names the token, and the same projected volume carries a ConfigMap, written by the bootstrap Job, with the fingerprints of the 8091 server CA and the trust root. Ruralz Control verifies the token against an `enrollment.serviceAccounts[]` entry of its process configuration, applied on reload: the `cluster`, the `issuer` (the cluster's OIDC issuer URL), the `audience`, the `subjects[]` (`NAMESPACE/NAME`) and an optional `caFile`; Enrollment and mTLS states the checks and how the issuer's keys are fetched. Ruralz Control never sends its own service account token to an issuer, only to the API server of its own cluster. A Node refused with `RZ-CP-003` re-enrolls in the background while it keeps serving.

### Backups

A backup holds all the Control Store does: hashes of passwords and API tokens, sealed TOTP secrets, CA keys, the audit log and every Revision. It leaves Ruralz Control only encrypted to operator public keys whose private halves stay offline and signed by the online key, its CA and online keys wrapped once more under the key-encryption key ([Backup, restore and `postgres`](04-control-plane-and-gitops.md#backup-restore-and-postgres)). The recipients come from process configuration, never from a request, so a stolen `admin` credential downloads a file it cannot read, and each download is audited. A restore drops every session, API token and unredeemed token, needs an anchor set the offline root signed, and accepts earlier Node certificates only beside a signed Node revocation list.

### The database of a Control Store

With `controlStore.driver: postgres`, Planned (M4: Multi-region), the records of a deployment stand in a [database](04-control-plane-and-gitops.md#control-store-in-postgresql) that somebody else may administer. What the connection string opens, whoever administers the server opens too, and who has a standby, a dump or the write-ahead log reads as much:

| What the tables hold | Whoever reads them | Whoever writes into them |
|---|---|---|
| Records: Revisions, definitions, accounts, role bindings, Nodes, the audit log | Learns them, as from an opened [backup](#backups). Passwords, tokens and sessions stand there as hashes | Changes, adds and removes them, as in any store. The digest over the log shows a log that went back or that was cut; it is no signature, so an entry that somebody appends with the right digest counts, and it can make them an `admin` |
| Keys: the online key, the CA keys, the secrets of TOTP | Gets none: each is sealed under the key-encryption key for its purpose and its ID, and that key never reaches the database | Cannot put in one that opens, nor one key in the place of another. An earlier one of the same purpose and ID opens again, as it does from a backup |
| [Letters](04-control-plane-and-gitops.md#letters-between-the-replicas) between the replicas, with the credential of a forwarded caller and the material of a Node | Learns which replica writes to which, when and how much | Delays and drops them, which costs the sender a wait, and never speaks for a replica: one that is changed, made up, sent again or from another deployment is dropped |

So the connection string is worth as much as an `admin` account. Keep its file like that of the key-encryption key, give its user no other purpose, and let nobody else write into the schema. A Node takes no Revision that the online key did not sign, whatever the tables say, and no online key that the offline trust root did not. Whoever writes into the tables can still have Ruralz Control sign for them, as an `admin` can, so export the [audit log](#audit-log): the entries outside the database show what was changed in it.

### Regional relays

A regional Ruralz Control, Planned (M4: Multi-region), stands in another Region, so it holds nothing that decides: no signing key, no key of a CA, no key-encryption key, and nothing of a Cluster that it does not serve ([What a relay sees](04-control-plane-and-gitops.md#what-a-relay-sees)). What it says about Nodes the leader checks against the record of the relay and, where a Node can sign, against the signature of that Node ([What the leader takes from a relay](04-control-plane-and-gitops.md#what-the-leader-takes-from-a-relay)). So a relay that somebody took over (T17) is worth this much:

| It can | It cannot |
|---|---|
| Withhold Revisions, revocations and anchor sets from its Nodes, which the age of the [signed mark](#the-signed-feed) shows, and refuse them, so that they enroll again or go to their second address | Have a Node run a Revision, a Plugin or an anchor set that the deployment did not sign, or sign anything for the deployment |
| Give a Node that has no Revision an earlier one, which was signed for its Cluster | Take a Node back behind an assignment, an anchor set or a revocation that it has |
| See the Revisions of its Clusters' Environments with the key hashes in them, the records of its Clusters' Nodes, and what these Nodes report | See a key, a credential of an operator, a user, an audit entry, or anything of another Cluster |
| Say of the Nodes of its Clusters that they are well or not, and what they run: a Rollout goes on or stops by that, a stream of such a Node elsewhere ends, and a revocation entry of these Clusters may be [collected](#collection-of-entries) too early | Say anything of a Node of another Cluster, or speak for another relay or for a replica |
| Enroll Nodes of its Clusters for keys of its own: with an Enrollment token that a Node shows it, which that uses up, and with the name of a service account that the leader's own `enrollment.serviceAccounts[]` admits | Move a Node to another key, or end the certificate that it uses: a renewal needs the signature of the Node, and a repeated `Enroll` gets the certificate of the first one |
| Conceal that a Node lost revocations that it once acknowledged | Forge the `Ack` of a revocation: the leader verifies the signature of the Node |

Once the relay is removed, the replicas refuse it on 8092 and its open connections end within a second (target). Its 8091 certificate stays good for a Node until it ends, after 90 days at most (target), so its address has to leave what the Nodes dial. The [runbook](../operations/04-high-availability-and-disaster-recovery.md#a-relay-is-compromised) has the steps. A rise of `ruralz_control_feed_dropped_total` is a sign of such a relay. Its other causes are worth finding too: a service account that only the settings of the relay admit, a Node before 0.6.0, which does not sign its renewals, a clock that is more than an hour ahead, and a Cluster that the relay just lost.

To take a Cluster from the [record of a relay](04-control-plane-and-gitops.md#the-clusters-of-a-relay) is no answer to one that somebody took over. The leader takes nothing more for that Cluster from it, and the relay gets nothing new of it. But it has what it had until then, and its 8091 certificate of that time names the Cluster until it ends. So such a relay has to be removed, and its address has to leave what the Nodes dial.

Whom a relay itself [takes its state from](04-control-plane-and-gitops.md#who-answers-a-relay) stands in certificates alone. The name that it dials on 8092 adds nothing to that: any replica of the deployment may serve any relay, and that it is a replica, and which one, is the URI SAN that the peer CA signed. So the address may be that of a load balancer, as long as this passes TCP through: one that ends TLS holds no key of a replica, and the relay refuses it. Replicas that dial each other check the advertised name as well, since each of them wants one certain replica.

A replica that the deployment removed while a relay was cut off is still a replica for that relay (T25). Who holds its key and sits at an address that the relay dials can feed it a state of their own making, until another replica answers the relay first or that certificate ends:

| Such a state can | It cannot |
|---|---|
| Keep new Revisions, revocations and anchor sets from the Nodes behind the relay; the age of the [signed mark](#the-signed-feed) shows that | Have a Node run a Revision, a Plugin or an anchor set that the deployment did not sign |
| Give a Node that has no Revision an earlier one, which was signed for its Cluster | Take a Node back behind an assignment, an anchor set or a revocation that it has |
| Have Nodes enroll again, and give the Bundles that the relay holds to a stranger, as a Node that another Node CA vouches for | Give away what the relay does not have: a key, a credential, or a record of a Cluster that it does not serve |
| Name the other replicas as removed, or a position that no replica reached, so that the relay refuses all of them from then on | Undo what an operator does about it: a relay that is removed and joined anew begins with nothing |

The sign of it is a relay whose reports do not reach the leader, for which `RuralzControlRelaySilent` [alerts](10-observability.md#alert-rules). When a replica is removed because somebody may have its key, and a relay was cut off at that time, remove that relay and [join it anew](../operations/04-high-availability-and-disaster-recovery.md#a-relay-is-lost).

### Signed Revisions and Plugin artifacts

[ADR-0017](../adr/0017-artifact-signing.md) fixes what is signed; these trust policies decide whose signatures count.

| Trust policy | Contents | Lives in | Default |
|---|---|---|---|
| Anchor sets | Online signing keys signed by the offline root, plus the Plugin trust policy | Enrollment and root-signed `TrustUpdate` | Always verified |
| OCI Revision trust policy | Exact keyless issuer and subject pairs, or keys | `revisions` in the Node's `RURALZ_TRUST_POLICY_FILE` | `enforce` |
| Plugin trust policy | Publisher identities or keys, for Plugin artifacts, OCI policy artifacts and each `image` that a Bundle [pins by digest](02-configuration-model.md#content-pinned-by-digest) | Control mode: Ruralz Control's process configuration, which the root signs into the anchor sets that Nodes apply; file mode: `plugins` in the Node's `RURALZ_TRUST_POLICY_FILE` | `enforce`; `warn` in `ruralz dev run` |

Under `enforce`, an empty trust policy rejects everything (RZ-CFG-033, RZ-CFG-054 for a policy artifact, RZ-CFG-063 for a pinned image); identity patterns are opt-in. Verification is offline (pack 8.14); trust policies never live in a Bundle. Ruralz Control verifies commit signatures where approvals depend on authorship. After an emergency key removal, a Node refuses to boot a candidate or Last-Known-Good accepted from that key after `compromisedSince`, staying not ready until the Control Stream delivers; older ones boot.

`RURALZ_TRUST_POLICY_FILE` names, by an absolute path, a YAML file read through the restricted YAML profile at start, JSON accepted by a `.json` name, with `camelCase` keys; an unknown key, an invalid file or a file it names that cannot be read or decoded refuses start, as does a trust policy that names an identity without both of its parts or a pattern that does not compile. It holds these members:

| Member | Holds |
|---|---|
| `environment` | The Node's Environment |
| `trustedRoot` | The path of a Sigstore trusted root JSON file, a relative one resolving against the trust policy file's directory; required with keyless identities |
| `revisions`, `plugins` | The OCI Revision trust policy and the Plugin trust policy, each with the three members below |
| `mode` | `enforce` (default) or `off`; `warn` for `plugins` only |
| `identities[]` | Trusted keyless identities, each an `issuer` and a `subject`, or, opted into, an `issuerPattern` and a `subjectPattern`, RE2 patterns that must match the whole value |
| `keys[]` | Paths of trusted PEM public keys, relative ones resolving as `trustedRoot` does |

In Control mode the Plugin trust policy is the `pluginTrustPolicy` of Ruralz Control's [process configuration](04-control-plane-and-gitops.md#process-configuration) and, from there, of the root-signed anchor set, one form for both: the `mode`, `identities[]` and `keys[]` of `plugins` above, and `trustedRoot`. Neither names a file of a Node, so each entry of `keys[]` is a PEM public key itself and `trustedRoot`, required with keyless identities, the Sigstore trusted root's JSON object. An unknown member is refused, since a later release could narrow a policy with it. `ruralz trust sign`, the process configuration and the upload of an anchor set refuse a policy no Node can use.

A Node applies the policy of the anchor set it accepted last to every Plugin, policy artifact and pinned image from the next activation on, those it already runs or caches included. Without the member, and before Enrollment, it enforces and trusts nothing. A policy the Node still cannot use, as one a newer release signed, does not refuse the anchor set, whose keys the Node needs: it refuses every Plugin (RZ-CFG-033), policy artifact (RZ-CFG-054) and pinned image (RZ-CFG-063), naming the cause, until the next anchor set.

A signature of an OCI artifact is in cosign's format, so a signature cosign writes verifies on a Node and one Ruralz writes verifies with cosign: a Sigstore bundle whose DSSE envelope holds an in-toto statement of predicate type `https://sigstore.dev/cosign/sign/v1` with an empty predicate, its one subject the artifact's manifest digest carrying the signed annotations, stored as a referrer of that manifest, an OCI image manifest of artifact type `application/vnd.dev.sigstore.bundle.v0.3+json` whose one layer is the bundle. A message signature over the manifest digest verifies too and signs no annotation; a statement of another predicate type, such as an attestation, signs nothing. A verifier lists only those referrers, in the registry's order, through the referrers API or, where a registry has none, the referrers tag schema, and tries the first 16, each referrer manifest and bundle fetched by digest and at most 1 MiB, within 10 s (target), inside the fetch's 64 MiB and 30 s (target). A keyless bundle verifies when the log key of the local Sigstore trusted root verifies its transparency-log inclusion proof and at least one trusted timestamp, the log's signed entry timestamp or a timestamp authority's, falls within its certificate, which chains to a trusted certificate authority and names a trusted identity: an exact issuer and subject, or, opted into, RE2 patterns that must match the whole value. A key-based bundle verifies against a trusted PEM public key, ECDSA on P-256, P-384 or P-521, Ed25519, or RSA of 2,048 bits or more, with no timestamp. Either fails before any timestamp is parsed when one of its RFC 3161 timestamps is not DER, as the bundle format encodes them: DER's tag and definite length forms, each in its fewest octets, with every constructed element's content made of whole elements that end where it ends, and nothing after the response. So the BER decoder of `digitorus/pkcs7`, which sigstore-go's timestamp check links, never meets the forms only BER allows, where an element can claim content past its parent's end and a decoder that follows it exhausts memory on some hundred bytes ([source](https://github.com/digitorus/pkcs7/commit/331d6d549abe)). A timestamp whose elements nest deeper than 500 levels, that decoder's own bound ([source](https://github.com/digitorus/pkcs7/blob/7cfcfa4eef35/ber.go)) and far above the 18 levels a timestamp authority's response nests, fails as one that is not DER does. No valid signature among those tried, none listed included, is RZ-CFG-033, RZ-CFG-054 for a policy artifact or RZ-CFG-063 for a pinned image; a registry that cannot answer, or the 10 s passing, is transient.

An OCI Revision is an OCI image manifest of artifact type `application/vnd.ruralz.revision.v1` with the OCI empty config and one layer of media type `application/vnd.ruralz.canonical.v1+json` holding the Revision's `ruralz.canonical.v1` bytes, so the layer's digest is the Revision digest. The manifest annotation `org.opencontainers.image.created` makes every push a new manifest, and `oci://REPOSITORY@sha256:<64 hex>` names the manifest digest. A Node checks the layout and the signature before it reads the layer, within the 64 MiB and 30 s fetch limits (target), the content also within the size a Node accepts; a manifest of another layout, or content that does not hash to its layer digest or passes those sizes, is RZ-CFG-027.

The files a Revision [pins by digest](02-configuration-model.md#content-pinned-by-digest) travel in the same artifact. One layer of media type `application/vnd.ruralz.pinned.v1` per distinct pin follows the canonical bytes, in the order of the digests, so equal content is stored once. A layer's bytes are the file, its digest is therefore the pin, and its `org.opencontainers.image.title` annotation gives the first path, in byte order, that the Bundle pins it at. The manifest's signature covers every layer, and the fetch limits bound them together.

A pin without its layer is RZ-CFG-063. A layer that nothing pins, or that breaks the order of the digests, makes another layout, RZ-CFG-027. A pull reads these layers once the signature passed, at most 4 at once (target). A Revision that pins no file keeps its one layer.

With `--oci`, `ruralz bundle push` signs two annotations with the Revision: `ruralz.io/environment`, the Environment it was rendered for, and `ruralz.io/sequence`, in decimal one more than the highest sequence the repository's signed Revisions carry for that Environment. A file-mode Node reads its Environment from the `environment` of its trust policy file and takes, among a Revision's valid signatures, the one naming that Environment with the highest sequence. It refuses with RZ-CFG-033 a Revision no valid signature binds to its Environment, as when the trust policy names none, and one whose sequence is below the high-water mark it keeps in `${RURALZ_DATA_DIR}/lkg/sequence.json` (pack 8.11, [Last-Known-Good files](03-data-plane.md#last-known-good-files)). So neither another Environment's Revision nor an older one can replay, and a rollback pushes the older Revision again, which signs it at a new sequence.

A sequence equal to the mark passes only on the manifest whose digest the mark records, as a restart pulls that manifest again; on another manifest it is RZ-CFG-033, so two pushes that raced cannot replay each other. The mark rises only when a Revision activates, so one that fails activation leaves it. An absent file is mark 0; a file that does not parse, carries an unknown `format` or names another Environment than the trust policy refuses every OCI pull and raises the degraded reason `oci_sequence_mark_invalid` ([Degraded states](10-observability.md#degraded-states)).

Registry credentials come from one file in the container credential file format: `RURALZ_REGISTRY_AUTH_FILE` on a file-mode Node, the standard file or `--registry-auth-file` in the CLI ([CLI and API surface](../reference/01-cli-and-api-surface.md#bundle-verbs-in-detail)). Its `auths` entries hold `auth` (base64 of `user:password`), `username` and `password`, `identitytoken` or `registrytoken`; `credHelpers` names a helper per registry host and `credsStore` one for every other host, a helper being the `docker-credential-<name>` executable on `PATH` run with `get`. A credential goes only to the registry host and port it is keyed by, and to the token service that registry's challenge names; the client drops `Authorization` once a redirect leaves the registry's origin, as to a blob store, follows at most 10 redirects and none from `https` to `http`. A file-mode Node's registry connections reach the registry `RURALZ_CONFIG` names, allowed as process configuration whatever its address; every redirect target and token realm goes through [Secrets](#secrets) rule 6 with `RURALZ_FETCH_ALLOW`, and proxy variables apply only with `env-proxy`.

Ruralz Control reads the same format from the `credentialsFile` of each `registries[]` entry of its process configuration, for each repository it opens, and sends a credential only to that entry's own host. Its registry client dials no host that `registries[]` does not list, a registry's token service included, and follows a redirect only to a host the entry names in `redirectHosts[]`, without the credential ([process configuration](04-control-plane-and-gitops.md#process-configuration)). An error of any registry client names the host of a redirect without the query of its address, which can hold a signature that opens the blob store.

### Admin ports

Ports 9901 and 9902 bind all interfaces for kubelet probes, 9901 binding loopback only under `RURALZ_BIND_LOOPBACK`, and every path but `/healthz` and `/readyz` needs a credential on every interface, loopback included, because a Pod's containers share loopback. Three process settings, never Bundle fields and each an absolute path, hold the admin credentials (TB-9):

| Setting | Holds | Admits |
|---|---|---|
| `RURALZ_ADMIN_TOKEN_FILE` | The operator token | Every path |
| `RURALZ_ADMIN_METRICS_TOKEN_FILE` | The metrics token | `/metrics` |
| `RURALZ_ADMIN_TLS_DIR` | `tls.crt` and `tls.key` for admin TLS, optional `ca.crt` | Certificates chaining to `ca.crt` with `clientAuth` usage: `/metrics`, plus operator paths while an operator token is set |

A token file is a regular file holding 22 to 4,096 RFC 6750 `b64token` characters after trimming trailing whitespace; any other token file, or a TLS directory without `tls.crt` or `tls.key`, refuses start (exit 2). Token files, unlike the TLS directory, are re-read on change: rotation needs no restart, an invalid file keeps the last valid token, and removing one revokes its token until a valid file returns.

Bearer tokens are compared in constant time over SHA-256 digests and accepted only over TLS or from a loopback peer; without the operator token, `/tap`, `/config/dump`, `/debug/*` and `/test/messages` are off. Failures are 401 problem documents with RZ-AUTH-001 (no credential) or RZ-AUTH-002 (invalid) and `WWW-Authenticate: Bearer realm="ruralz-admin"`; admin without TLS is a reported cleartext hop. `/tap` and `/config/dump` use is logged with path, peer and credential kind, never the token. The bounds on the connections of each port, and on the time that one waits for its client, hold with a credential and without one ([Admin endpoints](03-data-plane.md#admin-endpoints), [Port limits](04-control-plane-and-gitops.md#port-limits)).

**A Node for tests.** `RURALZ_TEST_MESSAGES=true`, Planned (M4: Event ingress), opens one more path, `/test/messages`, by which an event source gets a message without its broker ([Messages of a test run](03-data-plane.md#messages-of-a-test-run)). Whoever uses it can do what anybody can who may write to the topics of the sources: have their Routes run with a value and headers of their choice, and so call the Upstreams. Nobody but the test run can:

- The setting is off by default, and no Bundle and no Revision turns it on. Without it the path is as unknown as any other.
- A Node starts with it only on loopback and with a Bundle from a path, so never in Control mode and never for clients of another host. It says in its process log that the setting is on.
- `ruralz test run --bundle` alone sets it. It draws a new operator token for the `ruralzd` that it launches, keeps the token in a private directory and ends that Node after the last case. `ruralz dev run` takes the setting out of the environment that it hands on.

The setting also keeps a test away from real messages, which a Node would take from others and confirm. A `ruralzd` of another release that does not know it would read them, so the CLI launches none before its usage text has named the setting ([Local ruralzd launched by the CLI](../reference/01-cli-and-api-surface.md#local-ruralzd-launched-by-the-cli)).

### Audit log

Every state change is audited, committed to the Control Store before the write returns and hash-chained ([Audit and security](04-control-plane-and-gitops.md#audit-and-security)). The leader exports committed entries to the audit sink across TB-14, at least once and retried from the Control Store, so on failure the export lags and never drops ([Control plane observability](10-observability.md#control-plane-observability)). Chain heads MUST be exported off-box (OQ-control-plane-and-gitops-12); a restore appends the fork record `control.restored`, which names the backup and its index, where the restored log leaves the old deployment's.

### Release supply chain

[Release, versioning and compatibility](../engineering/04-release-versioning-and-compatibility.md) owns the release supply chain: signed archives and images, a signed Helm chart, a CycloneDX SBOM per archive and image as an attestation, and SLSA Build Level 3 provenance.

## Compliance

Every audit event carries time, actor, role, source address, target, outcome and any Revision digest, never a secret. `sso.config.changed` is Planned (M5).

| Event | Emitted when |
|---|---|
| `session.created`, `token.created` | An operator signs in; an API token is issued |
| `session.failed` | Sign-in failures, aggregated per minute |
| `session.revoked` | A session or token is revoked |
| `user.changed` | A local account is created, enrolled or deleted, or a commit signing key of one is registered or removed |
| `rbac.binding.changed` | A role binding changes |
| `source.changed`, `crd.changed` | A Git source, credential reference or CRD changes |
| `definition.changed` | An Environment or Cluster definition is applied or deleted, or an error in `control/` or in the `Environment` and `Cluster` objects keeps a change from applying |
| `revision.recorded`, `revision.pushed` | A Revision is built and signed, or pushed by `ruralz bundle push` |
| `revision.rejected` | Validation or a digest check fails, or `requireApproval` refuses a push |
| `revision.tombstoned` | A Revision stops being a rollback target |
| `writeback.submitted` | A Ruralz Console write-back is pushed or fails |
| `rollout.changed` | A promotion or Rollout changes state or is approved |
| `node.token.issued` | An Enrollment token is issued |
| `node.enrolled` | A Node enrolls, or its certificate is renewed; the source names the regional relay that passed it on |
| `node.revoked` | `ruralz node revoke` runs |
| `node.quarantined`, `node.redelivered` | A Node is quarantined; its assignment is ordered sent again |
| `credential.revoked` | A revocation entry is added, collected, removed by an operator or refused |
| `trust-policy.changed` | The trust root is pinned, an online key is created or recorded, the key-encryption key is replaced, an anchor set or root link is accepted, or a Node or a regional relay presents a retirement record of this deployment |
| `signature.failed` | A signature fails at ingest or on a Node, that of a Plugin, a policy artifact or a pinned image included, or on an uploaded anchor set or root link |
| `control.backup.created`, `control.restored` | A backup completes or fails, or the Node revocation list is downloaded; a restore completes |
| `control.confirmed` | An operator confirms a restored Control Store, which ends its restore hold |
| `control.config.applied` | A replica applies a process configuration file, at start or on reload, with the file's digest |
| `control.ca.created` | The first serve of an empty Control Store creates or loads a CA |
| `control.join-token.issued` | A join token is minted, for a replica or for a regional relay with its Clusters |
| `control.replica.joined` | A join token is redeemed: the leader records the pending member, or the regional relay with its address and its Clusters. With the Control Store in PostgreSQL, a replica becomes a member, or comes back under another address |
| `control.replica.changed` | Planned (M4: Multi-region). An `admin` changes which Clusters a regional relay may serve; the entry names them before and after |
| `control.replica.removed` | A voter, a pending member or a regional relay is removed, its server ID revoked and with it its peer certificates |
| `control.leadership.transferred` | Leadership is moved off a replica on request, audited before it starts; a transfer that fails adds a failure entry |
| `control.finalized` | An upgrade is finalized, by an operator or the timed soak |
| `sso.config.changed` | An SSO provider setting changes |

Data-plane decisions are telemetry, not audit events. Other evidence:

- FIPS 140-3: the [FIPS build](#fips-build).
- Data residency: `AIModel.spec.allowedRegions` lists the Regions that may process a model's data. Validation refuses a candidate, embedding or moderation provider outside it (RZ-CFG-059), and a Node whose `RURALZ_REGION` is unset or not listed answers 403 `RZ-AI-015` before any provider call, so no content is generated, embedded, cached or logged there ([Data residency routing](06-ai-llm-gateway.md#data-residency-routing)). Of an `AIModel` that instead routes its Consumers to several Regions, `ruralz bundle audit` reports the conditions that a client can open and a Semantic Cache beside them ([Bundle audit](../reference/01-cli-and-api-surface.md#bundle-audit)). Residual (T21): access-log metadata stays in the serving Region, and operators steer clients.
- Prompts and completions: no log, metric or `/tap` event ever holds them. Only an `AIModel` with `captureContent: true` puts them on spans, after guardrail redaction, so the telemetry backend holds them too, in whatever Region it runs, which `allowedRegions` does not cover; `ruralz bundle audit` reports each such model ([Content capture](10-observability.md#content-capture)).
- Vulnerabilities: a published security policy, SM-13 and OQ-vision-and-positioning-6 (Cyber Resilience Act).
- Degradation metrics: fail-open Rate Limits ([ADR-0008](../adr/0008-rate-limiting-local-bucket-and-gcra.md)), cleartext hops, stale JWKS or marks.

## Open questions

| ID | Question | Options | Owner | Blocking? |
|---|---|---|---|---|
| OQ-security-and-identity-14 | Should `authz.geoip` enrich upstream requests? | (a) No; (b) Header; (c) `source.country` | security-and-identity | No |
| OQ-security-and-identity-17 | Which fields set client timeouts? | (a) Gateway `limits`; (b) Fixed | data-plane | No |
| OQ-security-and-identity-19 | One switch requiring TLS everywhere? | (a) No (current); (b) Gateway field | configuration-model | No |
| OQ-security-and-identity-20 | Set `http.Server.MaxHeaderValueCount` below its default of 500? | (a) Yes, so a flood costs less to parse, and a request over it gets the plain 431 (proposed); (b) Keep the default | tech-stack-and-libraries | No |
| OQ-security-and-identity-23 | Keyed digests; short-key code? | (a) SHA-256, RZ-CFG code (current); (b) HMAC-SHA-256 | configuration-model | No |
| OQ-security-and-identity-25 | Which field shares cache entries across principals? | (a) None; (b) Flag | configuration-model | No |
| OQ-security-and-identity-29 | Should TB-1, TB-3, TB-4 and TB-12 read "TLS when configured; cleartext reported"? | (a) Yes (proposed); (b) Require TLS | system-overview | No |
| OQ-security-and-identity-32 | What partitions an unbound identity without a subject? | (a) No principal (current); (b) `client_id` or `azp` (JWT) or the URI SAN (mTLS), merging a client application's users | security-and-identity | No |
| OQ-security-and-identity-33 | Which field gives a trusted hop's address when a proxy manages only `X-Forwarded-For` and the client sends its own `Forwarded`? | (a) A per-prefix `trustedProxies` setting naming each proxy's field (schema change); (b) `X-Forwarded-For` first; (c) `Forwarded` first (current) | security-and-identity | No |
| OQ-security-and-identity-46 | Is the cleartext hop of the `metadata-server` and `instance-metadata` sources to the host's link-local metadata server a degraded state, as other cleartext hops are? | (a) No: the address is the host's own and never leaves it, as the providers' own clients use it (current); (b) Yes, reported and audited like every cleartext hop | security-and-identity | No |
