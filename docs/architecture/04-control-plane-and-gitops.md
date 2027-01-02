# Control Plane and GitOps

## Summary

This document designs Ruralz Control (`ruralz-control`), the optional control plane behind differentiator (3), built-in control plane + GitOps: signed Revisions from Git, promotions, Rollouts over the Control Stream with ACK/NACK, Enrollment, Drift, Ruralz Console and the Control Store. Nodes keep serving their active Revision during a Ruralz Control outage and boot Last-Known-Good configuration after a restart. Readers: architects, contributors and operators.

## Scope and non-goals

In scope: `ruralz-control` internals, GitOps, Rollouts, the Control Stream ([ADR-0007](../adr/0007-control-stream-protocol.md)), Enrollment, certificates, Drift, Ruralz Console, RBAC, the Control Store ([ADR-0006](../adr/0006-control-store-raft-boltdb.md)), the REST API and the `RZ-CP` registry. "Pack 8.3" names a [foundation pack](../_meta/foundation-pack.md) section.

Non-goals: kinds and fields ([Configuration model](02-configuration-model.md)); Node compile ([Data plane](03-data-plane.md)); the threat model, key usages and certificate names ([Security and identity](08-security-and-identity.md), owner of [ADR-0017](../adr/0017-artifact-signing.md)); CLI flags ([CLI and API surface](../reference/01-cli-and-api-surface.md)); Helm and CRD packaging ([Deployment topologies](../operations/01-deployment-topologies.md), [ADR-0016](../adr/0016-kubernetes-helm-and-crds.md)); runbooks ([High availability and disaster recovery](../operations/04-high-availability-and-disaster-recovery.md)).

## Responsibilities and non-responsibilities

Ruralz Control is never on the request path (P3).

| Ruralz Control does | Ruralz Control never does |
|---|---|
| Builds signed Revisions per Environment from Git, `ruralz bundle push` or opted-in CRDs | Serves or inspects client traffic |
| Runs approved Rollouts with per-Node ACK/NACK, gates and rollback | Dials a Node; Nodes dial 8091 |
| Enrolls, renews and revokes Nodes; distributes trust anchors | Resolves `secretRef` or reads the State Store |
| Publishes each Cluster's promoted digest and Node count | Edits configuration outside its sources |
| Detects Drift; hosts Ruralz Console, REST API, RBAC and audit log | Gates features on a license (P1) |

### Behavior during a Ruralz Control outage

When Ruralz Control is unreachable or loses quorum, every Node keeps serving its active Revision and stays ready indefinitely (pack 8.5). A restarting Node waits up to 5 s for the Control Stream (target), then boots Last-Known-Good configuration and runs detached (pack 8.2).

| Unavailable | Consequence |
|---|---|
| New promotions, approvals and Rollouts | Commits queue |
| In-flight Rollouts and `ruralz rollout rollback` | Held; a new leader resumes the persisted plan |
| Enrollment and renewal | Nodes without Last-Known-Good stay not ready (pack 8.11) |
| Drift detection, Node status, key rotation | Paused until Ruralz Control returns |
| Logins and writes (quorum loss) | Existing sessions and tokens keep reading |
| Node count updates | Nodes keep the last count (pack 8.8) |

## Components

Every replica serves the REST API, Ruralz Console, Control Streams and, on Kubernetes, the [conversion webhook](#conversion-webhook); only the leader (Raft leader or `postgres` lease holder) runs watchers, the Rollout engine, Drift detector, signer and CAs. A [regional relay](#the-regional-relay), Planned (M4: Multi-region), is the same program without all of these but the Control Streams: it serves Nodes of other Regions from what a replica feeds it.

*Figure 1: one Ruralz Control replica; dashed edges leave the process.*

```mermaid
flowchart LR
    users["Operators, CI, forge webhooks, ruralz CLI"]
    git["Git repository"]
    oci["OCI registry, allowlisted"]
    k8s["Kubernetes API"]
    nodes["Nodes: Ruralz Gateway (ruralzd)"]
    peers["Other Ruralz Control replicas and relays"]
    subgraph ctl["Ruralz Control (ruralz-control) replica"]
        api["REST API 8090, the only operator write path"]
        con["Ruralz Console at /console"]
        rbac["RBAC, sessions, API tokens, revocation set"]
        gw["Git watcher and write-back, leader only"]
        crd["CRD watcher, leader only, off by default"]
        bld["Bundle validator and Revision builder"]
        sig["Signer and CAs, leader only"]
        ro["Rollout engine and gates, leader only"]
        dr["Drift detector, leader only"]
        cs["Control Stream server 8091"]
        aud["Audit writer"]
        fsm["Control Store: Raft metadata"]
        blob["Control Store: content by digest"]
        peer["Peer layer 8092: classes by certificate role"]
        conv["Conversion webhook 8093"]
        adm["Admin 9902"]
    end
    users -.->|"sessions, tokens or HMAC"| api
    con --> api
    api --> rbac
    api --> aud
    api --> ro
    api --> gw
    api -->|"write forwarding"| peer
    gw -.->|"Git objects, push"| git
    gw --> bld
    crd -.->|"service account"| k8s
    k8s -.->|"conversion requests"| conv
    crd --> bld
    bld -.->|"online Plugin check"| oci
    bld --> sig
    bld --> blob
    sig --> fsm
    ro --> fsm
    dr --> fsm
    aud --> fsm
    fsm -->|"committed assignments"| cs
    cs -->|"status forwarding: ACK, NACK, aggregates, Enroll"| peer
    peer -->|"aggregates on the leader"| dr
    fsm -->|"Raft; relay feed"| peer
    blob -->|"content replication and fetch"| peer
    peer -.->|"mTLS peer certificates, token Join"| peers
    nodes -.->|"Node dials: mTLS, or token for Enroll"| cs
```

### Replica roles

1. Replicas serve their Nodes from committed assignments, subject to [fencing](#fencing-stale-replicas); Enrollment and renewal go to the leader, or fail with `RZ-CP-004`.
2. Every replica keeps the latest status of its own Nodes in memory and reports it to the leader: an `Ack`, a `Nack` and a connect or disconnect at once, heartbeats as one aggregate every 5 s (target), through a bounded queue that drops the oldest ([Node status](#node-status)). A regional relay does the same through the replica that feeds it.
3. `clusterNodeCount` counts qualified Nodes: ready Nodes that ACKed a Revision and stayed connected 10 minutes (target), each qualification recorded per `node.id` in committed state. Only a qualified Node missing three heartbeats (target) lowers it, and only once the replica holding its aggregates has been up and fresh for a 5-minute reconnect grace (target), which a replica loss or leader failover restarts, and the loss of a regional relay for the Clusters of that relay alone, so Ruralz Control restarts, failovers and lost streams never collapse it ([Ruralz Control availability](11-scalability-and-distributed-state.md#ruralz-control-availability)). Large decreases publish at once, and increases rise at most 10% per minute, with an alert (target); each published value is committed through Raft.
4. 8092 authorizes the [classes](#the-classes-of-8092) of its connections by certificate role. The leader re-authorizes forwarded writes as their original principal. Under `postgres` the same requests of the replicas pass through the database as [sealed letters](#letters-between-the-replicas), with the same bounds in time, and 8092 serves regional relays alone.
5. A replica waits at most 10 s for another one that is silent (target), and so do a replica and a regional relay for each other, so one whose host vanished holds nothing up for the minutes that TCP alone would wait. That is the time to connect, TLS handshake included, on both sides, and for each call of Raft but a large snapshot and the request to take over that ends a [leadership transfer](#leadership-transfer), which gets one election timeout. It is also the time for a whole status request, which then goes to the replica that leads by now, else to the next one. A forwarded request or a content transfer may take a living replica longer, so it ends only once nothing went over its connection for 10 s and Raft did not hear from the other replica either; the fetch of an object goes by its connection alone, since another replica may hold the object. The client of a forwarded request that ends so gets `RZ-CP-004`, or an answer that breaks off, though the leader may have carried the request out. A `Join` has 30 s in all (target).

A new leader continues every Rollout from committed state, its timers included: an open gate window keeps its start and its end. It evaluates no gate until every Node the gate counts reported to it, or one ACK timeout passed since the election or the last loss of a replica, and it queries external gates anew at once. What only reports say, such as since when a Node is not ready, starts over.

#### The classes of 8092

Each connection names exactly one class by ALPN, over TLS 1.3, and the role in the certificate of its peer decides whether it may:

| Class | Opened by | Carries |
|---|---|---|
| `ruralz-raft` | Raft members | Raft's own calls |
| `ruralz-forward` | Raft members | Requests to the REST API, from a follower to the leader |
| `ruralz-status` | Replicas; relays, Planned (M4: Multi-region) | Status requests: the reports on Nodes, `Enroll`, renewals, retirement records, marks and certificates. What a relay sends goes on to the leader, and [which kinds](#what-the-leader-takes-from-a-relay) those are is one list |
| `ruralz-content` | Replicas; relays, Planned (M4: Multi-region) | Content objects by digest. A replica stores and fetches, a relay fetches alone, and only [what it may see](#what-a-relay-sees) |
| `ruralz-feed` | Relays, Planned (M4: Multi-region) | The [relay feed](#relay-feed) |
| `ruralz-join` | Whoever holds a join token, without a certificate | One `Join` ([Certificates and replica join](#certificates-and-replica-join)) |

A peer gets at most 64 MiB/s over all its connections (target), with Raft's ahead of the others. A relay has at most 64 requests and 4 objects under way at a replica (target). A peer that is refused, such as one that was removed, loses its open connections within 1 s (target), and no connection outlasts the certificate of its peer. Two exceptions let the other side learn why: a forwarded request under way still gets its answer, and a feed ends after a last message, for which it has 500 ms (target).

### Process configuration

Ruralz Control's own settings are process configuration, never a kind or field, so they never change a Revision. `ruralz-control` reads one YAML file named by `RURALZ_CONFIG` (pack section 2) with `camelCase` keys; `RURALZ_DATA_DIR` holds the Control Store and `RURALZ_LOG_LEVEL` the log level. Secrets appear only as file paths, never inline, so the file itself holds no secret. Every replica SHOULD carry the same file; the leader's copy governs leader-only work, and each replica exports its file's digest so a mismatch shows on the Drift screen. The `postgres` Control Store is Planned (M4: Multi-region).

| Setting | Holds | Applies |
|---|---|---|
| `git.url`, `git.branch`, `git.credentialsFile`, `git.knownHostsFile`, `git.caFile`, `git.bundles[]` | The repository holding `control/` and, in `bundle/`, the default Bundle; its tracked branch, `main` by default; and the files Ruralz Control [reaches it with](#repositories-and-credentials) for fetch and write-back. Each `git.bundles[]` entry binds the Environments its `environments[]` lists to the Bundle in `directory`, `bundle` by default and `.` for the root, of the repository at `url`, with its own `branch`, `credentialsFile`, `knownHostsFile` and `caFile`. Every other Environment renders the default Bundle, and none is bound twice, here or in `crd.bindings[]`. Entries that track the same branch of the same `url` name the same files. Without `git.url`, no Git source runs | Reload |
| `webhooks[].source`, `webhooks[].secretFile` | The secret that signs the [webhooks](#change-detection-and-pull-request-validation) of one repository, read for each request; `source` is its `url` as `git.url` or a `git.bundles[]` entry writes it. Several entries may name one source, as while its secret changes | Reload |
| `registries[].host`, `registries[].credentialsFile`, `registries[].redirectHosts[]` | The allowlist the online Plugin check and the [Plugin pull relay](#plugin-pull-relay) dial: a registry as `HOST[:PORT]` and a container credential file, of which only that host's credentials are used, and for that host alone; without the file, pulls are anonymous. A registry that sends downloads to a blob store redirects them, which is followed only to a host that its entry names in `redirectHosts[]`, each as `HOST[:PORT]` without a pattern: over `https`, at most 10 times (target), without a credential and for no other request. For `ghcr.io` that is `pkg-containers.githubusercontent.com` ([source](https://docs.github.com/en/actions/reference/runners/self-hosted-runners)), and for `docker.io` `production.cloudfront.docker.com` ([source](https://docs.docker.com/desktop/setup/allow-list/)). A token service on another host, such as `auth.docker.io`, needs an entry of its own. Empty means every online check and relay fetch fails | Reload |
| `pluginTrustPolicy` | Control-mode Plugin trust policy (pack 8.14), with the members `mode`, `trustedRoot`, `identities[]` and `keys[]` ([Signed Revisions and Plugin artifacts](08-security-and-identity.md#signed-revisions-and-plugin-artifacts)), checked when the file is read. It reaches Nodes only in the next root-signed anchor set; the online Plugin check verifies under the accepted set's policy, and under this one until a set is accepted | Next anchor set |
| `crd.bindings[].namespace`, `crd.bindings[].environment`, `crd.controlKinds` | CRD source per Environment, off when empty; `controlKinds` also reads `Environment` and `Cluster` CRDs. An Environment is bound once and named by no `git.bundles[]` entry; one namespace may be the source of several Environments. Either setting has the leader name the [conversion webhook](#conversion-webhook) in the CRDs | Reload |
| `sources.allowUngated[]` | Environments whose `requireApproval` still admits `ruralz bundle push`; the audit entry of each such push says so | Reload |
| `enrollment.nodeCap`, `enrollment.mintingQuota` | Per-Cluster Node cap and token minting quota (OQ-control-plane-and-gitops-23) | Reload |
| `enrollment.serviceAccounts[]` | Kubernetes service accounts whose projected tokens [enroll](#enrollment-and-mtls) Nodes without a minted token, each entry with `cluster`, `issuer` (the OIDC issuer's `https` URL), `audience`, `subjects[]` (`NAMESPACE/NAME`, at least one, no pattern) and an optional `caFile`, the PEM CA bundle that verifies the issuer instead of the system roots. Two entries with one issuer and audience never admit a subject into two Clusters | Reload |
| `relay.peers[]` | Planned (M4: Multi-region), on a [regional relay](#the-regional-relay) alone: the addresses `HOST:8092` that it dials, and no others. One may be a load balancer that passes TCP through to 8092 of all replicas, as [who answers](#who-answers-a-relay) stands in the certificate. Without it the relay dials the peer that its join named, and the replicas that the feed names | Reload |
| `relay.clusters[]` | Planned (M4: Multi-region), on a regional relay alone: those of [its Clusters](#the-clusters-of-a-relay) that it serves, each named once; without it all of them | Reload |
| `controlStore.driver` | `raft` (default) or [`postgres`](#control-store-in-postgresql). A data directory belongs to the driver it started with, so the other one refuses it: a change is a [Control Store move](#backup-restore-and-postgres), which opens a new `storeEpoch` | Restart |
| `controlStore.postgres.urlFile` | The file that holds the [connection string](#control-store-in-postgresql) of the database, with its password; required with `postgres` and without effect with `raft`. The file is read again for every new connection, so a changed password needs no restart | Restart |
| `controlStore.finalizeAfter` | The [timed soak](#finalizing-an-upgrade): how long the finalize conditions must hold before the leader finalizes by itself, a duration; unset means no timed soak | Reload |
| `keyEncryptionKeyFile`, `previousKeyEncryptionKeyFile` | The key-encryption key: a file of exactly 32 random bytes, such as `openssl rand -out kek 32` writes, the same on every replica, which wraps the online key and the CA keys in the Control Store with AES-256-GCM, each bound to its purpose and ID. A replica given `previousKeyEncryptionKeyFile`, the key it replaces, opens what that key wrapped, and the leader rewraps every such key under the new one in one entry. With `postgres` the [letters between the replicas](#letters-between-the-replicas) are sealed under keys that derive from it too | Restart |
| `trust.rootKeyFile` | The offline trust root's public key, one PEM `PUBLIC KEY` block holding an ECDSA P-256 key; the Control Store then keeps the root's chain, which root links extend ([Revision signing and verification](#revision-signing-and-verification)) | First `serve` on an empty Control Store |
| `signer.driver` and its settings | The online key's holder: `local`, the default, in the Control Store, or an external signer: `vault-transit` with `signer.vaultTransit.address` (https), `keyName`, `tokenFile`, `mount` (default `transit`), `namespace` and `caFile`; `aws-kms` with `signer.awsKms.keyId` and `region`, credentials from the AWS SDK's default chain; `gcp-kms` with `signer.gcpKms.keyVersion`, the key version's resource name, and `credentialsFile`, a service account key, else Application Default Credentials; `azure-key-vault` with `signer.azureKeyVault.vaultUrl` (https), `keyName` and `keyVersion`, the newest when unset, credentials from Azure's default chain. Each external signer reads its key at start, which must be an ECDSA P-256 key, and pins that version; one it cannot open is RZ-CP-014 | Restart |
| `api.tlsCertFile`, `api.tlsKeyFile` | 8090 TLS; without them the server CA issues it | Restart |
| `telemetry.otlp.endpoint`, `telemetry.otlp.caFile` | OTLP traces, metrics and logs over TLS per TB-12: an `https` endpoint, verified against `caFile` or else the system roots; unset means `/metrics` on 9902 and JSON logs on stdout only | Restart |
| `audit.retentionDays` | The [audit retention](#audit-and-security) in days, an integer, 365 by default (target) | Reload |
| `bootstrap.adminCredentialFile` | One-time [bootstrap credential](#bootstrap-credential), such as a chart-generated Secret; unset, the first `serve` writes one to `${RURALZ_DATA_DIR}/bootstrap-credential`, readable only by its user | First `serve` on an empty Control Store |
| `bootstrap.restoreHold` | `true` starts the deployment in the [restore hold](#backup-restore-and-postgres), for a rebuild from Git | First `serve` on an empty Control Store |
| `ca.node`, `ca.server`, `ca.peer` | Each a `certFile` and a `keyFile`: a CA certificate that signs certificates and the ECDSA P-256 key it certifies, PEM, which the first serve loads instead of generating that CA, such as escrowed CAs in a rebuild ([Certificates and replica join](#certificates-and-replica-join)) | First `serve` on an empty Control Store |

Reload means on SIGHUP or a change of the file, which each replica checks every second (target), validated first: an invalid or unreadable file keeps the previous settings, logs the error and counts `ruralz_control_config_reloads_total{result="refused"}` once until the file changes again; an applied file counts `result="applied"`, and a changed setting that applies only at restart is logged until then. Each replica exports its applied file's digest as `ruralz_control_config_info{digest}` and in its status reports, and audits every file it applies, at start too, as `control.config.applied` with the digest, through the leader, which builds the entry from its own clock and the membership, taking only the digest from the replica. OTLP settings live in this file, the log level in `RURALZ_LOG_LEVEL` (OQ-observability-11, option (b)).

`ruralz-control` takes no flags or arguments: its settings are the `RURALZ_*` process settings of pack section 2 and this file. The Go runtime also reads `GOMEMLIMIT`; where that is unset, `ruralz-control` sets the memory limit of the runtime at start to 90% (target) of the lowest memory limit of its cgroup and those above it, and logs the value, as `ruralzd` does ([Capacity planning](../operations/03-capacity-planning.md#formulas)). It exits 0 after a stop, 2 when it refuses to start, as for an invalid file or setting, an argument, a missing `RURALZ_ADVERTISE` on a first serve, a data directory that names another address or belongs to the other Control Store driver, a port another process holds, or a Control Store that halts before the replica serves from it, and 1 when it fails or halts while serving, or after a [panic](#faults).

The file of a regional relay, Planned (M4: Multi-region), holds `relay`, `registries[]`, `enrollment.serviceAccounts[]` and `telemetry` alone, and may be empty. Any other setting refuses the start with its name, the key-encryption key above all, which must not lie on that host. The `RURALZ_*` process settings hold for a relay as for a replica. A `relay` in the file of a replica refuses the start too.

`enrollment.nodeCap` is how many Nodes with a valid certificate a Cluster may hold, 10,000 by default (target), and `enrollment.mintingQuota` how many Enrollment tokens may be minted for it within an hour, 1,000 by default (target). Each is a whole number of at least 1 that holds for every Cluster, or a mapping of `default`, such a number, and `clusters`, such numbers by Cluster name; either member may be left out:

```yaml
enrollment:
  nodeCap: 5000
  mintingQuota:
    default: 500
    clusters:
      prod-eu-west: 2000
```

This file also names the [audit sink](10-observability.md#control-plane-observability) with `audit.otlp.endpoint`, an `https` endpoint, and `audit.otlp.caFile`, which default to the `telemetry.otlp` values when unset; and names in `backup.recipientFiles[]` the PEM files of the public keys every [backup](#backup-restore-and-postgres) is encrypted to; and names in `metrics.prometheus.url`, `metrics.prometheus.caFile` and `metrics.prometheus.tokenFile` the Prometheus store that [external Rollout gates](#rollout-plan-batches-and-gates) query, so Git never holds the store's credentials.

`metrics.prometheus.url` is the base URL of the store's HTTP API, which the leader queries at `/api/v1/query` below it. It is an `https` URL, its server verified against the PEM certificates of `caFile` or else the system roots, or an `http` one to a loopback address, such as a proxy beside the replica, since whoever can alter an answer on its way decides a gate. It holds no user information, query or fragment: a store that needs authentication takes the bearer token in `tokenFile`. Neither file is set without a URL, nor `caFile` with an `http` one. The settings apply on reload, and the leader reads both files at every query, so a renewed token or certificate needs none.

#### Bootstrap credential

The first `serve` on an empty Control Store stores the credential's hash and audits it as `token.created`. The credential is `rzboot1.` followed by the base64url of 32 random bytes; one `bootstrap.adminCredentialFile` holds must have that form, else the first serve refuses to start. It is a bearer credential for exactly three things: creating the first `admin` and `security-admin` at `POST /api/v1/access/users`, only global `admin` and `security-admin` bindings, each answered with an enrollment token its person redeems; minting join tokens, for replicas and regional relays, at `POST /api/v1/replicas`; and reading the fingerprints of the trust root and the server CA at `GET /api/v1/trust`, which the Helm chart's bootstrap Job gives the Node pods to pin. It expires 24 hours after that `serve` (target), or once a global `admin` and a global `security-admin` have enrolled and every join token it minted is redeemed; each account and join token it creates is audited as the bootstrap principal. A restore or a later `serve` never imports one.

Of several replicas that start at once on an empty `postgres` database, the one that gets the lease begins the deployment, so the operator finds the credential in its data directory, and its log names the file. Another one that had written a credential before it lost that race removes the file, which never counted, and says so. Whether the deployment is new shows only once the Control Store loaded, so under `postgres` the file of `bootstrap.adminCredentialFile` is checked then.

### Node process configuration

The scheme of `ruralzd`'s `RURALZ_CONFIG` selects the mode: `ruralz-control://` Control mode, `oci://` OCI file mode, and a path file mode. The three `*_FILE` variables are process settings of [pack section 2](../_meta/foundation-pack.md#2-canonical-names), each naming a file by its absolute path: the trust policy and registry credentials files are read at start, the token file again for every Enrollment. The token file lies outside `RURALZ_SECRET_ROOT` ([Security and identity](08-security-and-identity.md)).

| Setting | Holds | Mode |
|---|---|---|
| `RURALZ_CONFIG=ruralz-control://HOST:8091` | Control mode and the address Nodes dial, a replica or relay: a host name or IP address, an IPv6 one in brackets, and a port, both required. One other after a comma, and no third, is the Node's [second address](#a-second-address), Planned (M4: Multi-region) | Control |
| `RURALZ_CONFIG=oci://REPOSITORY:TAG` or `oci://REPOSITORY@sha256:<64 hex>` | A signed OCI Revision: a tag is polled with jitter and pulled by digest, a digest is pinned | File |
| `RURALZ_CONFIG` as a path | A source Bundle directory, rendered with the process environment and no overlay, or a rendered one-file Bundle ([Rendered Bundle](02-configuration-model.md#rendered-bundle)) | File |
| `RURALZ_ENROLLMENT_TOKEN_FILE` | The `ruralz node token` output, or in Kubernetes the pod's projected service account token, which an `enrollment.serviceAccounts[]` entry admits ([Enrollment and mTLS](#enrollment-and-mtls)); used until `${RURALZ_DATA_DIR}/identity/` holds a valid identity, and again whenever the Node has to [enroll again](#the-nodes-side), as when Ruralz Control refuses that identity with `RZ-CP-003` | Control |
| `RURALZ_TRUST_POLICY_FILE` | The Node's Environment and its OCI Revision and Plugin trust policies, in a YAML file read through the restricted YAML profile, JSON accepted, whose unknown key or invalid content refuses start ([Signed Revisions and Plugin artifacts](08-security-and-identity.md#signed-revisions-and-plugin-artifacts)); unset means an empty policy, so `enforce` rejects every signed pull | File |
| `RURALZ_REGISTRY_AUTH_FILE` | Registry credentials in the container credential file format, each sent only to its host; in Control mode Nodes pull Plugins through Ruralz Control's [Plugin pull relay](#plugin-pull-relay) instead, so each artifact leaves the registry once per replica ([OCI artifact](05-wasm-plugin-system.md#oci-artifact)) | File |

In Control mode, Plugin trust arrives only in anchor sets, and a set `RURALZ_TRUST_POLICY_FILE` is refused at start. A Control-mode `ruralzd`, a handover successor included, also refuses to start without `RURALZ_ENROLLMENT_TOKEN_FILE` while its data directory holds no valid identity, since nothing could ever configure it. Each refusal is exit 2. `RURALZ_REGISTRY_AUTH_FILE` and `RURALZ_OCI_POLL_INTERVAL` have no use in Control mode: the Node logs a warning for each that is set.

### Plugin pull relay

In Control mode, Nodes pull Plugin and policy artifacts and [content pinned by digest](02-configuration-model.md#content-pinned-by-digest) from Ruralz Control. Every replica serves a read-only OCI distribution pull API under `/v2/` on 8091, which `oras-go` reads like any registry: `GET` and `HEAD` of manifests, of blobs and of an artifact's referrers, each by digest and never by tag. A request needs a Node certificate that passes the Control Stream's own admission check and reaches only the artifacts that recorded Revisions of the Node's Environment name, with their signatures. The relay checks the digest and size of every object and no signature: Nodes verify every relayed artifact's digest and signature as they verify a registry pull, so a faulty relay can fail a pull and never change what a Node runs.

The base path `/v2/` says whether the replica would keep a Control Stream of the Node now, which a Node asks before it goes back to [its first address](#a-second-address). It answers 200 with `{}`, or else 503: while the replica stops, while it is stale for so long that it ends its streams ([Fencing stale replicas](#fencing-stale-replicas)), and while it sheds new ones (bound 6 of [Heartbeat and backpressure](#heartbeat-and-backpressure)). Pulls by digest go on meanwhile.

A Node asks for the repository named by the artifact's registry, then its repository. The registry is one path component, its port after an underscore, since a repository name holds no colon: `registry.example.com:5000/team/geo` is `registry.example.com_5000/team/geo`. An IPv6 address is written as its eight groups of four hexadecimal digits, joined by hyphens after `ipv6__`.

A pinned `image` is pulled like any other artifact, while a pinned `file` comes from the Bundle and from no registry. A Node asks for such a file as the blob of its digest in the repository `pinned`, whose one component no registry's repository can have, and gets it only when a recorded Revision of its Environment pins that digest. At the first request for a file, the replica copies it into the cache below from the content store, where the builder put it ([Building and recording a Revision](#building-and-recording-a-revision)). It hashes the file before it caches it, and reads at most 2 files at once, each within the 30 s of a registry fetch (target).

- **Fetches.** A replica fetches an object at the first request for it, only from a registry of the `registries[]` allowlist, or a host its entry names for redirects, with the credentials bound to the registry's own host ([process configuration](#process-configuration)), under the size and time limits of a Node's own pull ([OCI artifact](05-wasm-plugin-system.md#oci-artifact)). Requests for one object share one fetch, which outlives the request that started it, so an artifact leaves the registry once per replica, however many Nodes pull it. A replica has at most 8 registry requests in flight (target), and a failed fetch answers every request for its object for 5 s (target) before the registry is asked again.
- **Signatures.** A signature attached after its Revision was recorded still reaches Nodes: a listing of an artifact's signature referrers older than 1 minute (target) is asked for again, and the last one answers while the registry does not.
- **Cache.** `${RURALZ_DATA_DIR}/relay/` holds each object in a file named by its digest, and the last listing of each artifact's signatures. A replica hashes a file an earlier process wrote before serving it, and fetches one that does not match again. After each change of what recorded Revisions name or pin, and every hour (target), it evicts whatever none of them leads to, and it evicts nothing while a Revision's record cannot be read. The cache counts in the Control Store volume ([Capacity planning](../operations/03-capacity-planning.md)) and in no backup: an empty replica fills it from the registry and, for pinned files, from the content store.

Failures use the OCI error format and keep the meaning they have in a pull from the registry itself, so the Node's pull ends with the same error:

| Condition | Status | OCI error code |
|---|---|---|
| No Node certificate, or one the Control Stream refuses with `RZ-CP-003` | 401 | `UNAUTHORIZED`, its message naming `RZ-CP-003` |
| A repository, manifest or blob no recorded Revision of the Environment names, or the registry no longer holds | 404 | `NAME_UNKNOWN`, `MANIFEST_UNKNOWN`, `BLOB_UNKNOWN` |
| A registry outside the allowlist, or one that refuses the credentials | 403 | `DENIED` |
| Content that does not hash to its digest | 502 | `DIGEST_INVALID` |
| Content above its size limit | 502 | `SIZE_INVALID` |
| The registry or the replica's Control Store does not answer; a pinned file its content store does not hold yet; referrers of an artifact this replica does not know; a Node that it cannot judge, which the Control Stream tells `RZ-CP-004`, as of a Cluster that a [regional relay](#the-regional-relay) does not serve | 503 | `UNAVAILABLE` |
| The base path of a replica that would keep no Control Stream of the Node now | 503 | `UNAVAILABLE` |
| Another method, or a path outside the pull API, such as a tag listing | 405, 404 | `UNSUPPORTED` |

Referrers of an unknown artifact are unavailable, never an empty list: a client reads an empty list, and a 404, as an unsigned artifact, while another replica may already hold the Revision. `ruralz_control_relay_requests_total`, which leaves out the base path, `ruralz_control_relay_fetches_total` and `ruralz_control_relay_cache_bytes` measure the relay ([Observability](10-observability.md#control-plane-observability)).

## GitOps model

Git is the source of truth (P5); Ruralz Console never edits the Control Store directly.

### Repository layout

```text
platform-gateway/
  bundle/                     the Bundle, rooted at ruralz.yaml
    ruralz.yaml               the only Gateway
    routes/  upstreams/  policies/  plugins/  consumers/  ai/
    overlays/
      staging/                patches for Environment staging
      prod/                   patches for Environment prod
  control/                    outside the Bundle, read by Ruralz Control and the CLI;
    environments.yaml         SHOULD need separate forge review
    clusters.yaml
  tests/                      ruralz test run cases
```

Ruralz Control reads Git objects, never a working tree; it and the CLI reject symlinks, gitlinks and LFS pointers as RZ-CFG-001, as the loader does any entry that is neither a regular file nor a directory ([Configuration model](02-configuration-model.md#discovery-and-base-merge)). One in place of `control/` or of a Bundle's directory is rejected alike, and a repository without `control/` defines nothing. `Environment` and `Cluster` stay outside the Bundle (RZ-CFG-017), so adding a Cluster never changes a digest.

### Repositories and credentials

The Git source and its credentials come from [process configuration](#process-configuration) (TB-7). A repository's URL reads `https://HOST[:PORT]/PATH`, `ssh://[USER@]HOST[:PORT]/PATH` or `[USER@]HOST:PATH`, the SSH user `git` unless named. It never holds a credential, so logs, audit entries and the REST API show it as written, and no Git connection is cleartext.

| Transport | `credentialsFile` | How the server is verified |
|---|---|---|
| HTTPS over TLS 1.2 or later | One line: `TOKEN`, sent as the password of the user `git`, `USER:TOKEN` or `Bearer TOKEN`; without the file, requests are anonymous | Its certificate chains to `caFile`, else to the system roots; a redirect is followed only on the URL's own host and port |
| SSH | A private key without a passphrase, required | It proves a host key that `knownHostsFile`, required and in the OpenSSH `known_hosts` format, lists for the URL's host and port; a SHA-1 signature proves none |

These files are read for each connection, so a rotated token, key or host key needs no reload. HTTPS connections to Git and to registries go through the proxy `HTTPS_PROXY` names, less the hosts of `NO_PROXY`; SSH ones are direct. A server that requires the `multi_ack` capability, as Azure DevOps does, cannot be a source, since go-git does not implement it ([source](https://github.com/go-git/go-git/blob/v5.19.5/_examples/azure_devops/main.go)).

### Branch-to-Environment mapping

The mapping is trunk-based (OQ-system-overview-11): one tracked branch feeds every Environment, each rendering the same commit with its overlay and variables. An Environment that a `git.bundles[]` entry binds renders that entry's branch and directory instead.

```yaml
apiVersion: ruralz/v1beta1
kind: Environment
metadata:
  name: prod
spec:
  overlay: prod                 # selects bundle/overlays/prod/
  promotion:
    from: staging               # the commit must reach complete in staging first
    requireApproval: true       # ruralz rollout approve before any prod Rollout exists
---
apiVersion: ruralz/v1beta1
kind: Cluster
metadata:
  name: prod-eu-west
spec:
  environment: prod
  region: eu-west-1
  rollout:
    strategy: canary
    canary: {percent: 10, bake: 15m}
    autoRollback: true
```

Promotion moves a commit, never a digest (pack 8.1). Once a commit's Revision reached `complete` in every Cluster of `promotion.from`, the target Environment queues a promotion record (source, Environment, digest) of its own build of that commit; without `promotion.from` its newest successful build queues. The record replaces an older one that did not start. Under `promotion.from`, a commit whose build failed in the target Environment queues nothing there, nor does, in any Environment, a build whose Revision was deleted since; no older commit takes the place of either.

With `requireApproval`, an `approver` runs `ruralz rollout approve` once per record, for every Cluster; Reject in Ruralz Console, the REST API or `ruralz rollout reject --env NAME --digest sha256:DIGEST` discards it. A change to an `Environment` or `Cluster`, in `control/` or a CRD, that relaxes a gate is flagged `security` and applies only after approval, never to its own commit ([Applying definitions](#applying-definitions)).

### Applying definitions

At each new commit, the leader applies what `control/` defines before it builds any Environment, each change audited as `definition.changed`. A definition the commit no longer holds is deleted.

| Change | Applies |
|---|---|
| One that relaxes no gate, such as a new Environment or Cluster, an overlay, variables or a Rollout plan | At once |
| Dropping `promotion.requireApproval`; dropping or changing `promotion.from`; loosening an [external gate](#rollout-plan-batches-and-gates) of a Cluster; moving a Cluster to another Environment; deleting an Environment that has either promotion gate; deleting a Cluster that has an external gate, or whose Environment has a promotion gate or is another's `promotion.from` | After approval |
| One that, without a change that waits, would leave a reference to a missing Environment or a promotion cycle | With the change that waits |
| Any, at a commit where `control/` has an error such as RZ-CFG-006 or RZ-CFG-009 | Not at all: the definitions in force stay, and the errors are recorded and audited |

An external gate is loosened when no entry left in `rollout.gates[]` is as strict: the same query, an `interval` no longer and a `threshold` no wider. Every one is when the strategy becomes `all-at-once`, which runs none, so an entry under it is no gate yet. Another `name` changes nothing about a gate.

What waits is one promotion of kind `definitions`, approved or rejected as a Revision's is, by approvers who did not author the change. A newer commit's replaces it, one with nothing left to change is withdrawn, and a rejected one is asked for again only by a newer commit. The commit itself still builds, and promotes under the definitions in force.

One kind of source defines an Environment or Cluster, the Git source or the [CRD source](#crd-sources). A name in `control/` that an object of the running CRD source defines is RZ-CFG-008, so its commit changes no definition, and a promotion cycle through definitions of both is RZ-CFG-022. The definitions of a source that no longer runs stay in force: the one that runs takes over each that it defines too, deletes none of the others, and withdraws what still waits for approval. A definition, and the changes that wait together, hold at most 256 KiB as JSON (target), else RZ-CFG-001.

An Environment's record keeps where `control/` writes its `spec.overlay`, so a build that lacks the overlay reports RZ-CFG-009 there, as `ruralz bundle validate` does. A commit that only moves the line brings the record up to date without an audit entry.

A record completes at once, without approval or a Rollout, when every Cluster of the Environment serves its Revision already, as after a commit that changed only another Environment's overlay. Both gates are checked again when a promotion starts, against the definitions in force then; only the commit that relaxed a gate still meets the gates as they were before it. Definition changes that await their approval are replaced by newer ones of the same source.

### Change detection and pull request validation

The leader polls each tracked branch every 60 s (target), and a forge webhook at `/api/v1/hooks/git` has its repository fetched at once. The Git client is go-git, pure Go under Apache-2.0 ([source](https://github.com/go-git/go-git/blob/main/README.md)) ([source](https://github.com/go-git/go-git/blob/main/LICENSE)). It fetches each tracked branch shallowly into `${RURALZ_DATA_DIR}/git`, a cache that any leader fetches anew: 50 commits deep, and 1,000 when an Environment's last recorded commit lies further back (target).

One fetch takes at most 5 minutes, 256 MiB, 500,000 objects of up to 100 MiB each and 1 GiB unpacked (target). A fetch that fails, its authentication included, is `RZ-CP-011`: `GET /api/v1/sources` shows it, `ruralz_control_git_fetches_total` counts it, and it is repeated after 10 s, doubling to 5 minutes (target). Until one succeeds, the last fetched commit stays the branch's newest.

A webhook carries an HMAC-SHA256 under a `webhooks[]` secret, in any form of the table, which Ruralz Control compares in constant time. It is answered 202 and only triggers a fetch of the repository's tracked branches, at most one of each every 2 s (target): nothing in its body is read, so a replayed one costs a fetch and no more. A request that no secret signed is refused with `RZ-CP-018`, and so is one over the rate: a source address, an IPv6 address by its /64, may send 30 at once and one per second after that, and all of them ten times as many (target).

| Header | Value | Sent by |
|---|---|---|
| `X-Hub-Signature-256` | `sha256=` and the HMAC of the body in hexadecimal | GitHub ([source](https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries)), Gitea |
| `X-Hub-Signature` | The same; its older SHA-1 form is no signature | Bitbucket ([source](https://support.atlassian.com/bitbucket-cloud/docs/manage-webhooks/)) |
| `X-Gitea-Signature` | The HMAC of the body in hexadecimal | Gitea ([source](https://docs.gitea.com/usage/webhooks)) |
| `webhook-signature`, with `webhook-id` and `webhook-timestamp` | `v1,` and the base64 HMAC of ID, timestamp and body, keyed with the base64 that follows `whsec_` in the secret | GitLab signing tokens ([source](https://docs.gitlab.com/user/project/integrations/webhooks/)) and any sender of Standard Webhooks ([source](https://github.com/standard-webhooks/standard-webhooks/blob/main/spec/standard-webhooks.md)) |

A shared token sent as it is, such as `X-Gitlab-Token`, says nothing about the body and is refused.

Forge CI renders each pull request per Environment exactly as Ruralz Control does ([Configuration model](02-configuration-model.md#environment-substitution)): `ruralz bundle validate --environments control/environments.yaml` and `ruralz bundle build`; `ruralz bundle diff` against the Environment's Revision; and `ruralz test run`. Ruralz Control re-validates every commit; commit status needs forge adapters (OQ-control-plane-and-gitops-7).

### Commit authorship

A Revision's authors are the authors and committers of every commit its Environment gained: those the tracked branch has and the Environment's last recorded commit has not, across merges. They decide who may approve the Revision and how many approvers it needs ([RBAC and SSO](#rbac-and-sso)).

| Commit | Counts as |
|---|---|
| Its signature verifies against a key registered to a Ruralz Console user | That user, verified, whatever names and email addresses the commit carries |
| Ruralz Control wrote it back for a user | That user, verified |
| Any other, unsigned or signed with a key no user registered, such as a forge's own key on a merge commit | Its author and its committer by name and email address, unverified |
| History Ruralz Control cannot read whole: an Environment's first Revision, a rewritten branch, or more than 1,000 commits between the two (target) | One more unverified author beside those it can read |
| A change of the Environment's `overlay` or `variables`, in `control/` or its `Environment` object, which renders the same commit to another Revision | Its authors, among those of the first Revision that the Environment's source, not a push, builds with it |

Any unverified author means two distinct approvers. A Revision's record names every user among its authors and up to 64 others (target), then how many more there are. The authors of a Revision that never reached `complete` in every Cluster of its Environment carry over to the next one, whichever source builds it, so a later change of someone else never frees an author to approve their own.

An `admin` with step-up registers the keys at `/api/v1/access/users/{name}/signing-keys`, at most 16 per user (target), and a key belongs to one user. Ruralz Control verifies both kinds of signature Git makes. An SSH key, in `authorized_keys` form, is Ed25519, ECDSA on P-256, P-384 or P-521, RSA of at least 2,048 bits, or a FIDO security key's Ed25519 or ECDSA P-256 key; its signature is in the `git` namespace over SHA-256 or SHA-512. An OpenPGP key is an ASCII-armored public key block, whose expired or revoked keys and subkeys verify nothing. Whoever may push a commit can shape its signature, so Ruralz Control reads one in memory proportional to its size: an OpenPGP signature that holds another signature, or a packet with data after its last field, verifies nothing. Removing a key or its user ends what it proves for later builds; recorded Revisions keep their authors.

### Ruralz Console write-back and other sources

The Bundle editor reads an Environment's Bundle at the tracked branch's newest commit and validates an edit with the pipeline of a build, recording nothing: it answers the diagnostics, the digest and the diff from the Environment's newest Revision. The online checks, which fetch artifacts, need `editor`.

Submit commits the edit on the branch's newest commit and pushes it to a branch of its own, `ruralz/<environment>/<ulid>`, that reaches Nodes only after merge. The commit's author is the user, as `<user>@ruralz.invalid` unless the user's name is an email address, and its committer `Ruralz Control <control@ruralz.invalid>`. Ruralz Control records the commit and its user before it pushes, so a commit it did not push for a user is never taken for one; it remembers the 1,000 newest (target). An edit with errors may be submitted, since forge CI judges it as it does any pull request. Submit fails with `RZ-CP-012` when a file of the edit changed on the branch since the commit the editor read, or when the push fails, and `writeback.submitted` audits each with what became of it. After such a change the branch is fetched at once, so the editor can take its newest commit in. The server's report on the branch says whether a push succeeded. Without one, as when the answer is lost or empty, Ruralz Control asks the server for the branch: the push has succeeded when the branch is at the commit, and is otherwise sent again after a session that ended early, 5 times in all (target).

`ruralz bundle push` sends the files that make up the Bundle, every overlay included, and the expected digest. It also sends each pinned file whose bytes hash to a pin that names it ([Bundle verbs in detail](../reference/01-cli-and-api-surface.md#bundle-verbs-in-detail)). Ruralz Control re-renders the files (mismatch: RZ-CFG-027) and records the digest of the source tree in place of a commit: the same for every Environment the files are pushed to, so it passes `promotion.from` and `requireApproval` exactly like one. The Revision shows as Drift, and its authors are the pusher and whoever pushed the same files to another Environment.

For an Environment with `requireApproval` a push is refused with `RZ-CP-005`, audited as `revision.rejected`, unless `sources.allowUngated[]` names it, which the `revision.pushed` entry then records. A push repeated while its build is the Environment's newest changes nothing; after a newer build it is recorded anew.

A [CRD source](#crd-sources), off unless process configuration binds a namespace to an Environment, is that Environment's primary source in place of a Git path. An Environment has one primary source, a Git path or one bound namespace, never both.

### CRD sources

A namespace that `crd.bindings[]` names is the primary source of its Environments: its objects are one Bundle, which builds through the Revision pipeline of a Git source and promotes through `promotion.from` and `requireApproval` with the same gates and audit, so it shows no Drift. Only the leader reads and writes the objects, with the service account of its pod ([RBAC](../operations/01-deployment-topologies.md#t4-kubernetes-with-helm-hpa-and-crds)), and nothing else reads them ([ADR-0016](../adr/0016-kubernetes-helm-and-crds.md)). Outside a pod a binding is an error in the log, tried again with the backoff below.

| Step | Rule |
|---|---|
| Follow | The leader lists and watches the eight namespaced kinds of each bound namespace and, with `crd.controlKinds`, the cluster-scoped `Environment` and `Cluster`, in the version that the API server stores, as below. A list or watch that fails is tried again with full-jitter backoff from 1 s to 60 s (target) |
| Take | An object that is created or deleted, or whose `spec`, labels or annotations change, starts a window, whichever version its author applied it in. A field that is `null` [is not there](02-configuration-model.md#kubernetes-mapping), so one that becomes `null` or goes is the same change. The set is taken once it was quiet for 5 s (target), at the latest 60 s after its first change (target), so one apply of many objects is one change. A new status, a finalizer or an apply that changes nothing starts none |
| Identify | A digest over the kind, name and content digest of every object stands where a commit does. It names no namespace, so two namespaces that hold equal objects hold one change to `promotion.from`. The change's time is that of the newest change the API server recorded |
| Commit | A set that differs from the last one of its namespace commits with its authors and time before anything builds from it, audited as `crd.changed` once per author. A new leader lists every namespace again and finds what it committed, so it builds only the namespaces that changed |
| Build | The set builds for each bound Environment that is defined, and builds again when its `overlay` or `variables` change or the Git source built the Environment since. A Bundle that fails an offline check is a failed build and waits for the next change, or for higher schema levels ([Building and recording a Revision](#building-and-recording-a-revision)). One whose online check failed, for want of an artifact, is recorded so too and asked for again, as are a signature or a quorum that cannot be had, with the same backoff |
| Report | The [conditions](02-configuration-model.md#status-conditions-in-the-crd-path) of each object follow its builds, promotions and Rollouts, looked at once a second at most (target) and, while a Rollout runs, every 5 s for the NACKs of its Nodes (target). They are written only when they change, at most 100 objects a look (target), and a write that fails is tried again with the same backoff and delays no build |

The leader reads the objects of a kind, and writes their conditions, in the version that their CRD stores, because that takes no conversion. The CRDs of release `0.5.0` store `ruralz.io/v1alpha1` and those of a later one `ruralz.io/v1beta1`, and any replica may find either. The API server says which: its discovery document of each version, `/apis/ruralz.io/<version>`, holds a `storageVersionHash` for every kind ([source](https://github.com/kubernetes/apimachinery/blob/v0.38.0/pkg/apis/meta/v1/types.go)). By default every service account may read that ([source](https://kubernetes.io/docs/reference/access-authn-authz/rbac/#discovery-roles)), so a leader without a right on the CRDs learns it too.

The leader asks before each list and watch, at most once a second for all of them (target). A CRD that changes ends the watches of its objects, so the leader learns of another stored version at once and lists the objects again in that one. They are the same objects, so nothing is taken, built, audited or written. While the API server does not answer, the version it named last holds. Where it names none, or one that Ruralz Control cannot tell, the leader reads in the newest version served, through the [conversion webhook](#conversion-webhook) if that takes one, and the log says that the stored version is not known.

An object stays in the version that it was last written in, so after a change of the stored version one kind can have objects stored in two. Without the webhook the API server reads the objects of a kind only in a version that all of them are stored in. A list or watch that the API server fails, or does not answer within 5 s (target), is therefore followed at once by a list in the next version. Only when every version fails is the source in an outage, as below: until the API server reaches the webhook, which at the start of a deployment takes a first replica that is ready, or until the leader has taken the webhook out of the CRD.

An object records which field managers changed it and when, never which user: `kubectl`, Helm and GitOps tools name themselves, and any client may choose its name ([source](https://kubernetes.io/docs/reference/using-api/server-side-apply/)). The authors of a change are therefore the field managers that changed an object since the last set, at most 100 (target), and none is verified, so under `requireApproval` a CRD change always needs two distinct approvers ([RBAC and SSO](#rbac-and-sso)). A deletion names nobody. The API server's own audit log holds the users ([source](https://kubernetes.io/docs/tasks/debug/debug-cluster/audit/)). The entries of the source's builds and definitions name the actor `kubernetes` and the namespace, or the cluster's objects.

An API server outage, a missing permission, a missing CRD or an object that the API server cannot convert stops the new changes of that source and nothing else: the last set stays, and its builds, promotions and Rollouts go on. Once an outage lasts 5 s (target) the log names the kinds and the reason, and nothing is taken until every kind is read again and the window has passed anew. A namespace holds at most 20,000 objects and 64 MiB (target), the limits of any Bundle (RZ-CFG-001): one that passes them is one change that fails, whatever changes in it, and it is listed again, at most every 30 s (target), once it holds less.

A namespace has no overlays: its Environments differ by their `variables`, and one whose definition sets `overlay` fails to build (RZ-CFG-009). A namespace that never held an object builds nothing, and one that lost its last object is a change that fails for want of a `Gateway` (RZ-CFG-016), so Nodes keep their Revision.

With `crd.controlKinds`, the `Environment` and `Cluster` objects of the cluster are one set too, taken and committed the same way. It is checked as a whole, its schema, its references (RZ-CFG-009) and its promotion cycles (RZ-CFG-022), and changes definitions only without an error, so half an apply changes nothing. Its errors are recorded, audited and shown by `GET /api/v1/sources` as those of `control/` are. A change that relaxes a gate waits for approval as one in `control/` does, and a set that no longer asks for it withdraws it ([Applying definitions](#applying-definitions)).

An object whose name the running Git source defines is alone in not being accepted: its `Accepted` condition says which source has the name, the definition stays that source's, and the other objects of the set apply. The set deletes only what it defined itself, and keeps an Environment that a definition of the Git source still names. Turning the setting off leaves its definitions in force, for the Git source to take over.

### Conversion webhook

From `ruralz.io/v1beta1` on, the CustomResourceDefinitions serve several versions, and Ruralz Control converts between them ([ADR-0016](../adr/0016-kubernetes-helm-and-crds.md)). The Kubernetes API server stores an object in the version that its definition says when the object is written, `ruralz.io/v1beta1`, and one written under an earlier definition stays in `ruralz.io/v1alpha1` until the next write. For any other version it asks the webhook that the definition names ([source](https://kubernetes.io/docs/tasks/extend-kubernetes/custom-resources/custom-resource-definition-versioning/#webhook-conversion)).

Every replica of a [Helm chart](../operations/01-deployment-topologies.md#t4-kubernetes-with-helm-hpa-and-crds) release serves the webhook on 8093, leader or not, through the Service `<release>-control-webhook`. A replica opens no 8093 when its release serves one version, or when its advertised address is not one the chart gives, since no Service leads to it then.

| Part | Rule |
|---|---|
| Request | `POST /convert` with a `ConversionReview` of `apiextensions.k8s.io/v1`, over HTTP/1.1 and TLS 1.3. The API server has no credential to show, so the port asks for none; it serves no other path and never redirects |
| Conversion | The [converters](02-configuration-model.md#hub-and-spoke-conversion) that Bundles go through, applied to an object as it is stored: its metadata, its status and fields that no schema defines stay as they are. No schema is checked, so the API server can read whatever it stores. A replica needs only the request for it, so it answers before its Control Store loads and without a quorum |
| Answer | Every object of the request, or none. A failure is one of the contract, `Failed` with the request's `uid` and a message of at most 1,024 bytes (target) that names the object, the release and the versions it serves. A request that cannot be read that far is an error of HTTP |
| Bounds | 16 MiB and 10,000 objects a request, 64 MiB of requests and answers at a time beside the first 64 KiB of each, 512 connections, one conversion for every two CPUs that Go uses, and 10 s to wait for a turn (target). A request over a bound that may pass is answered 503 with `Retry-After`, on which the API server asks again. A request arrives within 15 s and is answered within 30 s (target), the time the API server waits |
| Log | One record a minute at most (target) says how many requests failed and why, with the kind and name of an object, never its content |
| Metrics | `ruralz_control_crd_conversions_total` counts each request that gets an answer once: `converted`; `refused`, when it names what the release does not convert or cannot be read; `busy`, a 503 over the bounds; `failed`, a fault of Ruralz Control. `ruralz_control_crd_conversion_duration_seconds` is the time from its arrival to its answer, with the wait for a turn. What is not a `POST /convert` of JSON counts nowhere |

No file can name the webhook, because its Service and its CA are those of one deployment. The leader does: it writes `spec.conversion` of the ten definitions, and nothing else of them, under the field manager `ruralz-control-webhook`. It does so only while process configuration has it read objects, `crd.bindings[]` or `crd.controlKinds`. It looks at the definitions every minute, and every 10 s while one is not as it should be (target). A change of a definition ends every watch of its objects, so the leader writes one only when it says something wrong.

| Status | What the leader finds | What it does |
|---|---|---|
| `single` | One version | Nothing, since nothing is converted |
| `early` | A version that the [Control Store version](../engineering/04-release-versioning-and-compatibility.md#ruralz-control-upgrades) does not serve yet, or that the release does not know | Changes nothing, and says to finalize the upgrade |
| `unnamed` | Several versions and no webhook | Names its own once that converts, through its Service, an object the leader sends it |
| `named` | The webhook of this deployment, which converts | Checks that the API server, too, reads an object in each version, which takes the webhook in one of them. One that differs from its own, such as in the CA, it corrects once its own converts |
| `other` | The webhook of another deployment of Ruralz Control, which converts | Leaves it: a definition names one webhook, and any deployment's converts for all |
| `failing` | A webhook that does not convert | Takes its own out after 3 minutes (target), as below. After the same time, which doubles whenever the other is named again, names its own in place of another deployment's, or takes that out where its own does not convert either |
| `foreign` | A webhook that is not of Ruralz Control, or a kind of another group | Leaves it |
| `missing`, `unread` | No definition, or one it cannot read | Looks again |

`GET /api/v1/sources` and the [Settings screen](#settings-screen) show each definition with its versions, the stored one, the webhook, the status and what there is to do, as the leader last saw it, and the log tells once of every new status and of every version that the objects come to be stored in. The conditions of an object say nothing of its definition.

A webhook that is named but not reached keeps the API server from reading an object in a version that it is not stored in. One such object fails every list that holds it, and keeps every watch of its kind in that version from opening, whatever namespace it is in. A write fails when the object, or what any of its field managers wrote, is in another version than the stored one. A firewall between the control plane of a managed cluster and its pods can cause all that while the leader reaches the webhook ([Network and ports](../operations/01-deployment-topologies.md#network-and-ports)).

When the versions differ in their `apiVersion` alone, as `ruralz.io/v1alpha1` and `ruralz.io/v1beta1` do, the API server converts without a webhook, so the leader takes its own out: after 3 minutes when the webhook does not answer the leader either, and after 1 minute (target) when only the API server cannot read through it. In the second case it is named again after 1 hour, a time that doubles with each such failure, up to 24 hours (target).

While an upgrade runs, replicas of two releases answer behind one Service, each converting what its own release serves. A definition may therefore gain a version only after [finalize](#finalizing-an-upgrade), once every replica converts it. One that gains `ruralz.io/v1beta1` earlier does no harm: it is `early` and names no webhook, and the API server converts by the `apiVersion`. For a later version with fields of its own, a replica of N-1 answers `Failed`, so objects cannot be read in the new version until the upgrade is finalized, while the stored version keeps working.

A definition that only comes to store another of the versions it serves asks nothing new of any replica. It may stand before the replicas of its release or come after them, and may go back.

A definition that names the webhook keeps naming it when the deployment goes, and then every read of an object in a version that it is not stored in fails, also those of `kubectl get` and of a namespace's deletion, which take the newest version. The leader of a [retired deployment](#a-retired-deployment) takes its webhook out, if the versions allow that. After an uninstall the clean-up Job of the Helm chart does ([Operating a release](../operations/01-deployment-topologies.md#operating-a-release)). No release rewrites stored objects before the one that drops a version, so `status.storedVersions` of a definition names every version it has stored ([Migration tooling](../engineering/04-release-versioning-and-compatibility.md#migration-tooling)).

## Bundle, Revision and Rollout lifecycle

*Figure 2: from pull request to signed Revision to canary Rollout.*

```mermaid
sequenceDiagram
    autonumber
    participant Dev as Developer
    participant G as Git repository
    participant CI as CI with ruralz CLI
    participant CT as Ruralz Control leader
    participant CS as Control Store
    participant N1 as Canary Nodes
    participant N2 as Remaining Nodes
    Dev->>G: open pull request
    G->>CI: pull request event
    CI->>CI: ruralz bundle validate, build and diff per Environment
    CI-->>G: status and diff for reviewers
    Dev->>G: merge to the tracked branch
    G->>CT: signed webhook, or poll finds the commit
    CT->>G: read the commit's Git objects
    CT->>CT: validate, render per Environment, online Plugin check
    CT->>CT: canonicalize, digest, size check, sign
    CT->>CS: content and diff to a replica quorum, then Raft entry
    CT->>CS: promotion record queued, approval if required
    CT->>CS: Rollout pending with baseline, plan stored, next assignmentSeq
    CT->>N1: Snapshot or Delta with signed assignment
    N1->>N1: verify digest, signatures, epoch and sequence, then swap
    N1-->>CT: Ack means active
    N1-->>CT: Heartbeats with per-Revision counters during bake
    CT->>CS: gates pass, state progressing
    loop each batch, paced to Snapshot capacity
        CT->>N2: Snapshot or Delta
        N2-->>CT: Ack, or Nack classified deterministic or transient
    end
    CT->>CS: state complete, promoted digest advances
    CT-->>N1: HeartbeatReply with signed promotion
    CT-->>N2: HeartbeatReply with signed promotion
    N2->>N2: promote candidate to Last-Known-Good
```

### Building and recording a Revision

Per Environment the builder renders the Bundle with its overlay and `spec.variables`, runs every check ([Configuration model](02-configuration-model.md#validation-and-diff-semantics)), validation-only engines and GraphQL supergraph planning included, their size accepted ([Tech stack](../engineering/01-tech-stack-and-libraries.md#dependency-graph)), computes the `ruralz.canonical.v1` digest ([ADR-0003](../adr/0003-configuration-format.md)) and applies the [Snapshot size check](#heartbeat-and-backpressure), or records a failed build. Content, source tree, pinned files and `ruralz.diff.v1` diff reach a content-store quorum before a Raft entry records their digests; recording a recorded Revision again changes nothing. A pinned file is an object of its own, which every Revision that pins it shares, so the recorded source tree leaves it out. Without an online key (`RZ-CP-014`) nothing is built until there is one.

An Environment builds a commit once. It builds again when its `overlay` or `variables` changed or a [CRD source](#crd-sources) built it since, and a failed build also when the [Control Store version](../engineering/04-release-versioning-and-compatibility.md#ruralz-control-upgrades) renders at higher schema levels or serves another apiVersion, or when an online check failed for anything but pinned images past the source limit (RZ-CFG-001), which no retry changes: after 1 minute, doubling to 1 hour (target), and at once when the process configuration or the trust policy changed. The Git source and the CRD source each render one Bundle at a time, and beside them the requests, a push or the Bundle editor's validation, at most two (target).

A Revision's record names its source and authors, the schema level it needs per apiVersion, the impact classes of its diff and whether it grants a Capability. It also names every Plugin image and every `authz.opa` or `authz.cedar` policy artifact the Revision runs, as `REGISTRY/REPOSITORY@sha256:DIGEST`, with at most 4 signers of each (target), and every pinned `image` in the same form and every pinned `file` by its digest, each with the size of its content.

A build's diagnostics are those `ruralz bundle validate --env` reports for the same files and Environment, but for its [RZ-CFG-040 warnings](02-configuration-model.md#diagnostics-and-source-map), at the same positions and in the same words and order, and the online checks' after them ([Conformance suites](../engineering/03-testing-and-quality-strategy.md#conformance-suites)). A record keeps up to 256 KiB of them (target), errors before warnings, and says how many it leaves out; the answer to a push or to the Bundle editor's validation holds them all, up to 8 MiB (target).

The online Plugin check fetches these artifacts. It dials only allowlisted registries, binds credentials to one host, follows a redirect only to a host the registry's entry names, and stops at 64 MiB or 30 s (target); a registry outside the allowlist is RZ-CFG-028, as every other online check failure is, or RZ-CFG-063 for a pinned `image`, whose bytes also [count toward the source limit](02-configuration-model.md#content-pinned-by-digest) of the Bundle.

### Build and Revision retention

An Environment keeps its newest 50 builds and its newest 50 Revisions (target). After each build and every 10 minutes (target), the leader deletes the older ones that nothing in the table needs, each Revision in a Raft entry of its own, which the state machine refuses while the Revision is among the newest 50 or an accepted assignment or promotion names it. A deletion releases the content no other Revision shares, its pinned files included.

| Kept beyond the newest 50 | Why |
|---|---|
| The newest build and the newest successful one of each kind of source, with its Revision | They say what the source last gave |
| The newest successful build of a change in flight in an Environment before it, all the way up the `promotion.from` chain, with its Revision. In flight are a promotion that has not ended, one that stopped and may be retried, the last complete one, and what the first Environment of the chain built last | An Environment promotes the build it made of a change once those before it completed the change, however many newer builds it has by then |
| The Revisions of the Environment's own promotions in these states, those an unfinished Rollout moves between, and the rollback targets | A Rollout, a retry, a rollback or a Cluster the Environment gains may deliver them |
| The digests Nodes report as active or Last-Known-Good | Nodes run them |

What the Nodes of a Cluster report is whole only once the [reconnect grace](#replica-roles) of 5 minutes (target) passed after a new leader, the loss of a replica or that of a regional relay of the Cluster, so no Revision of its Environment is deleted before that.

### Revision signing and verification

Signing follows [ADR-0017](../adr/0017-artifact-signing.md) and pack 8.14; digest checks are always on.

| Step | Rule |
|---|---|
| Signed content | Revision: digest, Environment, key ID, time. Assignment: Cluster, Environment, digest, `rolloutId`, `storeEpoch`, `assignmentSeq`. Promotion: Cluster, `promotedDigest`, `storeEpoch`, `promotionSeq`. Anchor set: `version`, `storeEpoch`, online keys, server CA fingerprint, Plugin trust policy, optional `compromisedSince`. Revocation entry: Cluster, `storeEpoch`, its sequence and the revoked item in the REST API's form. Revocation high-water mark: sequence, Cluster, `storeEpoch`, issue time |
| Encoding | Each signed object travels as a `Signed` message: `payload`, the RFC 8785 canonical JSON of its signed content; `keyId`, the signing key's ID; and `signature`, an ASN.1 DER ECDSA P-256 signature over the SHA-256 of `payload`. A receiver verifies `payload` before it parses it, so a field a newer leader adds never breaks an older Node's verification ([Control Stream](#control-stream)) |
| Keys | The leader's online key signs everything except anchor sets, root links and retirement records, which only the offline trust root signs. By default the online key lives in the Control Store, encrypted under a key-encryption key. Optionally an external signer holds it instead, on Vault Transit or a cloud KMS (AWS, Google Cloud or Azure), and signs for the leader, so the key never enters the Control Store or a backup. [Process configuration](#process-configuration) selects the signer with `signer.driver`: `local`, the default, or `vault-transit`, `aws-kms`, `gcp-kms` or `azure-key-vault`, each with its own settings, such as `signer.vaultTransit.address`, `signer.vaultTransit.keyName` and `signer.vaultTransit.tokenFile`, or `signer.awsKms.keyId` and `signer.awsKms.region`. The CA keys stay encrypted in the Control Store whichever driver signs |
| Algorithm | ECDSA P-256 with SHA-256 through Go `crypto/ecdsa`, confirmed by the FIPS build's G3 check ([Tech stack](../engineering/01-tech-stack-and-libraries.md#fips-build)); an external signer MUST hold an ECDSA P-256 key, so Nodes verify every signature alike |
| Node verification | Before activation, and when a Node boots Last-Known-Good or its predecessor's candidate: digest (RZ-CFG-027), both signatures, and the Environment and Cluster from its `EnrollResponse`, else RZ-CFG-033. `lkg/` keeps the signed objects beside each Revision, the promotion too for Last-Known-Good, with the time the Node accepted each ([Last-Known-Good files](03-data-plane.md#last-known-good-files)); a key that a rotation retired since still verifies them at boot |
| Signed members | RFC 3339 times in UTC; digests and key IDs as `sha256:` and 64 lower-case hex digits, a key ID hashing the key's DER SubjectPublicKeyInfo. Revision: `digest`, `environment`, `keyId`, `time`. Assignment: `cluster`, `environment`, `digest`, `rolloutId`, `storeEpoch`, `assignmentSeq`. Promotion: `cluster`, `promotedDigest`, `storeEpoch`, `promotionSeq`. Anchor set: `version`, `storeEpoch`, `onlineKeys` (each `keyId` and `publicKey`, the DER SubjectPublicKeyInfo in base64), `serverCaFingerprint`, `pluginTrustPolicy`, `compromisedSince`. Root link: `version`, `previousKeyId`, `rootKey`. Revocation entry: `cluster`, `storeEpoch`, `sequence`, `item` ([Revocation items](08-security-and-identity.md#revocation-items)). High-water mark: `sequence`, `cluster`, `storeEpoch`, `issueTime`. Files and the REST API carry a Signed object as JSON with `payload` and `signature` in base64 |
| Recovery objects | Signed as every other object, for [backup and restore](#backup-restore-and-postgres). Backup manifest, by the online key: `headerDigest`, `plaintextDigest`, `index`, `storeEpoch`. Node revocation list, by the online key: `index`, `storeEpoch`, and `nodeIds` and `serials`, each sorted and present though empty, a serial in lower-case hexadecimal. Retirement record, by the trust root: `version`, `retiredStoreEpoch`, `serverCaFingerprint` |
| Anchor sets | `version` is the root signing time; Nodes persist the highest and reject a lower one, or an equal one with other content. The Control-mode Plugin trust policy comes from `pluginTrustPolicy` in [process configuration](#process-configuration) (pack 8.14); without one, signed-Plugin activation fails under `enforce`. `ruralz trust sign` refuses a set whose policy no Node can use, as does the upload, with `RZ-CP-024` |
| Rotation | (1) Rotate key (Settings or `/api/v1/trust`, `admin`) creates the new key, or with an external signer takes a new key the operator created in the signer, and exports its public half; after offline root signing, a `security-admin` uploads the anchor set that adds it at a higher `version`, and Ruralz Control publishes it. (2) Once connected Nodes ACKed, Ruralz Control signs with it and re-signs retained Revisions, assignments and promotions at the next sequences, sent as a `Delta` with empty `ops`, and every Cluster's [revocation feed](08-security-and-identity.md#the-signed-feed). (3) The old key retires once those Nodes report the new key in `activeSigningKeyId` and `lkgSigningKeyId` and no revocation entry or mark names the old one |
| Emergency removal | Starts when a `security-admin` uploads a root-signed anchor set without the key, opening a higher `storeEpoch` and carrying `compromisedSince`; Ruralz Control then re-signs at once, awaiting no ACK. A Node refuses to boot a candidate or Last-Known-Good whose assignment or promotion it accepted from that key after `compromisedSince`, by its own clock, and stays not ready until the Control Stream delivers; older ones boot. `compromisedSince` holds for every key the set does not list, those that earlier sets dropped included, and the earliest one counts, so Nodes that missed a set judge alike |

The trust root starts as the key `trust.rootKeyFile` names on the first `serve`; the Control Store keeps its chain, each root link, with the next root's key, signed by the root before it, and anchor sets verify against the newest root. `ruralz trust sign` signs anchor sets, root links and retirement records on the root's host ([Trust root verbs](../reference/01-cli-and-api-surface.md#trust-root-verbs)). The leader verifies an anchor set against the chain, its order, above the accepted `version` and opening or carrying the epoch, and its server CA fingerprint before proposing it, and a set or link it refuses is RZ-CP-024. Changes to the chain, the accepted set and the active key take turns on the leader, so each is checked against the one before it. Root rotations form a chain, each link signed by its predecessor; a Node older than the retained chain re-enrolls, as does one whose Cluster changes `spec.environment`.

The active online key is the newest key the Control Store holds that the accepted anchor set lists: a set dropping the active key makes the newest held key it lists active at once, while a key a set adds beside the active one waits for the rotation's acknowledgments. Keys are ordered by the index they were recorded at, never by a clock. With an external signer the leader signs only while the accepted anchor set lists the key the signer names. A restored deployment instead signs with the key `ruralz control restore --prepare` generated, held in the Control Store whatever `signer.driver` names, until a key the operator creates in the signer after the restore is rotated in.

`GET /api/v1/trust` answers what an operator and a Node's provisioning need: the fingerprints of the newest root and of the server CA, the chain with its links in Signed form, the current `storeEpoch`, the accepted anchor set, also in Signed form, and each held online key's public half with its state:

| State | The key |
|---|---|
| `active` | Signs; without one nothing signs, and a request that needs a signature is RZ-CP-014 |
| `pending` | Is the newest the accepted set lists, above the active one: the rotation switches to it |
| `new` | Is the newest recorded since the accepted set, for the next one to add |
| `retiring` | Signs nothing more: a newer key is active, or the accepted set or a later key passed it over |

Its `nextAnchorSet` is the file `ruralz trust sign` takes next: the held keys the accepted set lists and the `new` one, never a key that set left out, with the server CA fingerprint, the current `storeEpoch`, the leader's `pluginTrustPolicy` and the accepted set's `compromisedSince`. Before the first set it carries no `storeEpoch`, so signing it opens one. An emergency removal starts from the same file: the operator rotates, removes the stolen key's entry and `storeEpoch`, sets `compromisedSince`, and has the root sign it.

`POST /api/v1/trust/rotate` creates a key on every call, since a key still waiting for its set may be compromised too; once 8 created keys (target) wait unlisted it refuses another with 409 until a set lists the newest. With an external signer it records the key the signer names, and answers that key again while no set lists it; a key the deployment uses or used is refused with 409, as the operator first creates the next key in the signer and restarts Ruralz Control. `POST /api/v1/trust/anchor-sets` and `POST /api/v1/trust/root-links` take the file `ruralz trust sign --output-file` wrote. Each change is audited as `trust-policy.changed`, an upload with its payload's digest, and an upload whose signature does not verify as `signature.failed`.

Steps (2) and (3) of a rotation move by themselves, each derived from committed state and what Nodes report. The leader signs with the pending key once every connected Node reports the accepted anchor set, and every enrolled Node is connected or the 5-minute reconnect grace passed (target), so no Node on its way to another replica is missed. It then signs again every recorded Revision, 20 of them per pass since an external signer answers each over the network (target), and each Cluster's assignments and promotion at the next sequences; a Rollout under way keeps its state and timers. An old key retires once no connected Node reports it and no signature that is still served names it: that of a recorded Revision, of a Cluster's assignments or promotion, or of a revocation entry.

After an emergency removal the key that is left signs at once, and after a new `storeEpoch`, which forgets every assignment, each Cluster's follow from its Rollout under way, else from its last `complete` one. A Revision signed again names the new `keyId` and the time of the new signature. No key changes during the [restore hold](#backup-restore-and-postgres).

### Rollout plan, batches and gates

`Cluster.spec.rollout` has `strategy`, `canary.percent`, `canary.bake`, `autoRollback` and the external gates `gates[]`; the other pack 8.3 batches and gates are fixed defaults (OQ-control-plane-and-gitops-3). A plan is a content object of format `ruralz.plan.v1`: its members' `node.id`s sorted by the stable hash of `node.id` and Rollout ID, the batch boundaries in that order, the canary set first, and one digest per batch. The Cluster's delivery record names the plan, how many batches are dispatched, the assignment they receive and the one every other Node keeps, so any replica derives a Node's assignment from committed state alone.

| Plan element | Default |
|---|---|
| Members | Connected Nodes without those that drain or are late. A Node is late while the Cluster serves it a Revision and it has yet to ACK its first one. It is not late when no Node ACKed any, or when none is served to it, as before the Cluster's first Rollout completed or while a quarantine keeps the Revision from it. Once the plan dispatched, its connected Nodes stay members. ACKs commit as bitmaps every 250 ms (target) |
| `all-at-once` | One batch, no gate window; it fails too when Nodes lag and none ACKed |
| First Rollout | `all-at-once` whatever `strategy` says, as its record then reads: while no Rollout completed in the Cluster and no Node there runs a Revision, a canary protects nothing, and no request reaches its Nodes for a gate to count |
| Canary set | `canary.percent` of members rounded up, at least one, by stable hash of `node.id` and Rollout ID |
| Canary gate | For `canary.bake`: no deterministic NACK, every canary Node ACKed and ready, 5xx ratio at most 1 percentage point above baseline (target) |
| Batches | 25%, 25%, then 50% of the rest (target); under `canary`, each gated for max(30 s, 3 × `heartbeatInterval`) (target) |
| Minimum sample | 200 requests per gate (target); a thin canary gate pauses; a thin batch passes with a warning |
| Baseline | The counters of Nodes on the previous Revision; where they hold fewer than 200 requests, the larger of that sample and the Cluster's prior 15 minutes as far as the leader saw them (target). Stored at creation |
| ACK timeout | 60 s from the last byte sent, then 3 retries before the Node lags and is quarantined (target); Nodes awaiting admission or behind a stale replica are pending |
| Nodes that leave | A batch waits up to the reconnect grace for its members; one still not connected counts toward nothing until it ACKs, like a late Node. A Node that is gone without an ACK, or that loses its stream each time it is sent the assignment, lags and is quarantined after 4 ACK timeouts; one gone for as long after its ACK lags too, without a quarantine (target). One that drained before it left, or whose identity is refused, counts toward nothing |
| Quarantine | The Node receives no assignment up to the one it failed and counts toward no gate; the Cluster's next assignment, one signed again included, a new `storeEpoch` or an `operator`'s re-delivery releases it |
| Lagging threshold | More than max(1, 5% of the batch) lagging Nodes, quarantined ones included, fails the batch (target). In a batch after the canary set, a Node that is not ready for one ACK timeout lags too |
| Late or zero Nodes | Late Nodes join the final batch and never lag. A plan whose members, even none, number below half the `clusterNodeCount` committed when the Cluster's last Rollout reached `complete` (target) stays `pending`, or `paused` once dispatched, re-planning as Nodes return, until members reach that share or an `operator` resumes it with `ruralz rollout resume`, so a Cluster whose Nodes all left holds its plan until they return. Nodes that left together return one by one: once enough are back, the reconnect grace runs for the others, and none of them lags before it passed; an `operator` who resumes the Rollout gives them none. Where no Rollout completed with a count, as in a Cluster's first minutes, the size of the plan, and before it the count published now, stands in, or the size of the last complete Rollout's plan where that is larger; only without any does an empty plan complete at once |

Gates read the per-Revision request, 5xx and rejection counters Nodes report in heartbeats, cumulative per `rolloutId` ([Control Stream](#control-stream)); no single Node's counters decide a multi-Node gate, so a ratio that leaving out one of several Nodes would turn is thin. A gate window opens once no Node of the batch owes an ACK, and stays open past its end while a Node it counts is disconnected or not ready. The Rollout records how each gate ended, with its counters and values:

| Outcome | When | Then |
|---|---|---|
| `passed` | At the window's end, every Node the gate counts is connected, ready and heard since the window opened, the 5xx ratio is within its limit, and every external gate held | The next batch dispatches, or the Rollout completes |
| `failed` | At once: the 5xx ratio is above its limit, an external gate returned a value that does not hold, or a canary Node is not ready for one ACK timeout. Without a window: canary Nodes lag and none ACKed | The Rollout reverts, or pauses with `autoRollback: false` |
| `thin` | At the window's end the sample is below the minimum or one Node alone decides it, or every Node of the batch left | A canary pauses; a later batch passes with a warning |
| `no-value` | No query of an external gate returned a value since the window ended, for the longer of 5 minutes and three intervals (target) | The Rollout pauses |
| `waived` | An `operator` resumed the Rollout, which Ruralz Control had paused for a gate, lagging Nodes or a NACK | The batches dispatched by then pass |

Each entry of `Cluster.spec.rollout.gates[]`, named by `name`, adds an external gate, evaluated with the canary and batch gates: every `interval`, Ruralz Control runs its `prometheus.query`, PromQL that returns one value, against the store of `metrics.prometheus.url`, and the gate holds while that value stays at most `threshold.max` or at least `threshold.min`. The leader runs it as an instant query when the window opens, every `interval` and once after the window's end, and one value that does not hold fails the gate, whatever a later one says. External gates only add checks: none passes a batch that another gate fails. `all-at-once` has no gate window, so it runs no query.

No answer is no value: an unreachable store, an error, an empty result, several values, a histogram, and NaN, which a ratio without requests gives. It neither holds nor fails, since it says nothing about the Revision, so the window waits for a value and the Rollout then pauses for an operator to decide, with `autoRollback: true` too. A query takes at most 10 s, reads at most 1 MiB and follows no redirect, and at most 8 run at once (target).

Ruralz Control reproduces a claimed deterministic NACK by compiling the Revision as a Node does, its Plugin and policy artifacts and pinned content included; one that does not fail with the code the Node gave counts as transient and quarantines the Node. What depends on the Node never fails a Rollout alone, such as a `secretRef` it cannot resolve (RZ-CFG-026), a signature it refuses (RZ-CFG-033, or RZ-CFG-063 for a pinned `image`) or a feature that its release or, for HTTP/3, its FIPS 140-3 mode does not serve (RZ-CFG-040): there the lagging threshold decides. While a registry does not answer, the check runs again every 5 s, and a Node whose NACK stays unchecked for 4 ACK timeouts is quarantined (target). The record of a Rollout that a NACK failed carries the NACK's code and names the Node; that of one that failed for lagging Nodes does so for the first of them that refused the Revision.

With `autoRollback: true`, a deterministic NACK, failed gate or lagging threshold re-delivers the previous Revision wherever the new one activated. With `false` the Rollout pauses, and the Nodes whose NACK reproduced, before the pause or during it, are quarantined, so a resumed Rollout goes on without them. A Rollout that an `operator` paused decides nothing about such a NACK until it is resumed, and fails then.

A revert assigns the previous Revision to the whole Cluster at the next sequence. Until it ended the Rollout keeps its state, and its record's `revert` says since when it reverts and who asked for it. A revert allows three ACK timeouts per Node (target); connected Nodes that did not return are quarantined, and more than max(1, 5%) of the dispatched Nodes not returning, disconnected ones included, means `failed` (target). The first Rollout of a Cluster has no Revision to return to: it ends `rolled-back` if no Node activated its Revision, else `failed`. A previous Revision that is tombstoned is not delivered again: the Rollout pauses with `RZ-CP-023`, and `ruralz rollout rollback` is refused with it.

### Rollout states

The states match pack 8.3 exactly: `pending`, `canary`, `progressing`, `paused`, `complete`, `rolled-back` and `failed`, which means only that the revert could not finish and pages an operator. A promotion's Rollout exists only after approval, a revert's once it starts; either stays `pending`, the pack's queued state, until its plan dispatches, and a [held revert](#rolling-back-in-three-steps) also until an `approver` releases it. Dispatch waits until every enrolled Node is connected or the reconnect grace passed, unless as many members are connected as the Cluster had; `ruralz rollout status` names what a Rollout waits for. A `pending` Rollout whose Revision needs a higher schema level than a member serves (RZ-CFG-024) is discarded, so that it keeps no other Revision from its Cluster: its promotion waits for the Nodes in its place, and a revert is started again once they serve that level.

*Figure 3: Rollout states; failures follow `autoRollback`.*

```mermaid
stateDiagram-v2
    state "rolled-back" as RolledBack
    [*] --> pending: promotion approved or not gated, or revert started, Cluster free
    pending --> [*]: held revert rejected or a member serves too low a schema level, record discarded
    pending --> canary: plan dispatched, strategy canary
    pending --> progressing: plan dispatched, strategy all-at-once
    canary --> progressing: canary ACKs and gates pass after bake
    canary --> paused: rollout pause, or failure with autoRollback false
    canary --> RolledBack: failure with autoRollback true, or rollout rollback
    progressing --> complete: every non-quarantined Node ACKed
    progressing --> paused: rollout pause, or failure with autoRollback false
    progressing --> RolledBack: failure with autoRollback true, or rollout rollback
    paused --> canary: rollout resume when paused during canary
    paused --> progressing: rollout resume
    paused --> RolledBack: rollout rollback
    canary --> failed: revert could not finish
    progressing --> failed: revert could not finish
    paused --> failed: revert could not finish
    complete --> [*]
    RolledBack --> [*]
    failed --> [*]
```

On `complete` the promoted digest advances and matching Nodes promote their candidate to Last-Known-Good (pack 8.2). A reconnecting Node receives the Revision its persisted plan assigns, so reconnects cannot bypass a canary.

`ruralz rollout resume` continues the persisted plan in the state it was paused from. After an operator's pause an open gate window goes on with its times. After a pause for a gate, lagging Nodes or a NACK, the gates and lagging Nodes of the batches dispatched are waived, and those of the rest are not. A pause for too few Nodes ends by itself once they returned, and the batches left are then planned again with the Nodes connected.

Every change of a Rollout or a promotion is audited as `rollout.changed` in the entry that commits it, and so is an approval that separation of duties refuses, as a failure. Ruralz Control keeps the newest 50 Rollouts of a Cluster and the newest 100 promotions of an Environment (target), and beyond them those under way, a Cluster's last Rollout of each rollback target and of a promotion, and an Environment's last complete promotion. It deletes older records, whose history stays in the audit log.

### Rolling back in three steps

During `canary`, `progressing` or `paused`:

```bash
CONTROL="--control https://control.shop.example:8090 --token-file ${HOME}/.ruralz/token"
ruralz rollout status $CONTROL prod-eu-west                    # 1. find the Cluster's active Rollout
ruralz rollout rollback $CONTROL 01J9ZK3M7Q8R2T4V6X8Y0A1B2C    # 2. re-deliver the previous Revision
ruralz rollout status $CONTROL 01J9ZK3M7Q8R2T4V6X8Y0A1B2C      # 3. confirm the state is rolled-back
```

In Ruralz Console: (1) select the Rollout, (2) choose Roll back, (3) confirm by typing the Cluster name.

A `complete` Rollout is terminal. To revert it, an `operator` passes step-up TOTP and starts a Rollout of the replaced Revision, or chooses Revert in Ruralz Console. The revert skips `promotion.from` and approval but follows `spec.rollout` (OQ-control-plane-and-gitops-18). An older target, a diff with `security` impact or a Capability grant, or one that cannot be told because a Revision fails the validation of this release, gets `RZ-CP-006` until another `approver` approves: the held revert waits as a `pending` Rollout, the Cluster's active Rollout for `RZ-CP-009`, until `POST /api/v1/rollouts/{id}/approve` releases it or `/reject` discards it.

A revert never delivers a revoked hash: one to a tombstoned Revision gets `RZ-CP-023`, and a pending one whose target is tombstoned meanwhile is discarded. A Revision that is not among the last 10 `complete` in the Cluster (target) gets `RZ-CP-017`; one for another Environment, `RZ-CP-016`.

### Rollouts after a restore or a rebuild

A restored Control Store may be older than what Nodes run, and one rebuilt from Git knows no Rollout. Once no [restore hold](#backup-restore-and-postgres) is in force, and every enrolled Node is connected or the reconnect grace passed, each Cluster without a Rollout under way continues with the active digest that most of its connected Nodes report, a tie going to its last `complete` Rollout:

| Most Nodes run | Ruralz Control |
|---|---|
| The Revision of the Cluster's last `complete` Rollout, or none | Signs its assignment and promotion for the current `storeEpoch`, an empty `Delta` for each Node that runs it |
| Another recorded Revision | Records it as a `complete` Rollout, adopted, with the Nodes a plan would have now as its count, and assigns and promotes it the same way; a pending Rollout then reverts to it |
| A Revision that is not recorded | Assigns nothing, so each Node keeps what it runs, until the Revision is recorded or another Rollout starts |

No Rollout starts in a Cluster before this is settled. A Rollout that the backup holds as `canary` or `progressing` goes on with its plan, and one an `operator` paused during the hold delivers nothing until it is resumed or rolled back. A Node whose identity the restore refuses counts as gone, since it returns under another `node.id`.

## Control Stream

Every Node dials 8091 and speaks `ruralz.control.v1.ControlStream`, a snapshot plus delta protocol with xDS-style ACK/NACK, not xDS ([ADR-0007](../adr/0007-control-stream-protocol.md)), built with `connectrpc.com/connect` in gRPC mode ([source](https://github.com/connectrpc/connect-go/blob/main/README.md)). Its messages use the `google.golang.org/protobuf` runtime; a pinned buf CLI with version-pinned local protoc-gen-go and protoc-gen-connect-go generates the messages and the connect service code hermetically, CI checks the committed output, and `buf breaking` gates the protos ([buf rules](../engineering/02-repository-layout-and-conventions.md#buf-rules)). The protos are `api/proto/ruralz/control/v1/control_stream.proto`; their Go code is `internal/gen/proto/ruralz/control/v1`, with the connect client and handler in its `controlv1connect` package.

On 8091, `Enroll` needs a valid token and every other RPC a valid, unrevoked Node certificate, the only source of `node.id`. `Enroll` takes an `EnrollRequest` and answers an `EnrollResponse`; on `Stream`, each message a Node sends is one member of a `StreamRequest` and each message Ruralz Control sends one member of a `StreamResponse`, the envelopes buf's naming rule gives the RPC, and the first message of every stream is a `Hello`.

| Message | Direction | Key fields | ACK/NACK semantics |
|---|---|---|---|
| `EnrollRequest` (RPC `Enroll`) | Node to Ruralz Control | `token`, `nodeId`, `csr`, `version`, `schemaLevels` | `EnrollResponse`, which consumes the token, or `RZ-CP-001`, `RZ-CP-002`, `RZ-CP-004` or `RZ-CP-010` ([Enrollment and mTLS](#enrollment-and-mtls)) |
| `EnrollResponse` | Ruralz Control to Node | `certificateChain`, `serverCa`, `trustRoot`, `rootLinks`, `anchorSet`, `cluster`, `environment`, and any `retirementRecords` | No ACK; the Node finds the token's trust root fingerprint in `trustRoot` or a root link and verifies the links after it, then the anchor set against the newest root |
| `StreamRequest` (RPC `Stream`) | Node to Ruralz Control | One of `hello`, `ack`, `nack`, `heartbeat`, `renewRequest` | The envelope of the messages below that a Node sends |
| `StreamResponse` | Ruralz Control to Node | One of `snapshot`, `delta`, `heartbeatReply`, `trustUpdate`, `revocationUpdate`, `renewResponse`, `reconnect` | The envelope of the messages below that Ruralz Control sends |
| `Hello` | Node to Ruralz Control, first on `Stream` | `activeDigest`, `lkgDigest`, `binaryVersion`, `schemaLevels`, `lastNonce`, `storeEpoch`, `assignmentSeq`, anchor-set `version` (`anchorSetVersion`), `revocationSeq`, and any `retirementRecords` it holds | `RZ-CP-002`, `RZ-CP-003` or `RZ-CP-004` ([Admission on 8091](#admission-on-8091)), or anchor updates, then `Delta` or `Snapshot` if needed, and revocation entries after `revocationSeq` |
| `Snapshot` | Ruralz Control to Node, chunked | `nonce`, `offset`, `totalBytes`, `chunk`, and on the first chunk `assignment`, `signature`, `promotion` | Verify, compile, swap, `Ack`; else `Nack`, keeping the active Revision |
| `Delta` | Ruralz Control to Node | `nonce`, `assignment`, `baseDigest`, `ops`, `signature`, `promotion` | Each op, a `DeltaOp` of `kind`, `name` and either `replace` or `delete`, replaces one resource of the `ruralz.canonical.v1` content, named by kind and name, with its new canonical form, adding it when absent, or deletes one by kind and name; empty `ops` carries only new signatures; a wrong patched digest is `Nack` RZ-CFG-027 |
| `Ack` | Node to Ruralz Control | `nonce`, `digest`, `storeEpoch`, `assignmentSeq`; for a `RevocationUpdate`, the Node's signature | Means active, not durable; stale nonces are ignored; counts per (`node.id`, `storeEpoch`, `assignmentSeq`), so a `Hello` matching the pending assignment's digest, `storeEpoch` and `assignmentSeq` is its `Ack` ([ADR-0007](../adr/0007-control-stream-protocol.md)) |
| `Nack` | Node to Ruralz Control | `nonce`, `digest`, `code`, `class` (`NACK_CLASS_DETERMINISTIC` or `NACK_CLASS_TRANSIENT`), `detail`, `signatureFailed` | Deterministic fails the gate once reproduced; transient is retried, and so is a `Nack` without a class. `signatureFailed` says that the `code` is that of a Plugin (RZ-CFG-033), a policy artifact (RZ-CFG-054) or a pinned image (RZ-CFG-063) whose signature did not pass. One of RZ-CFG-027 without a `nonce` answers no message: the Node's [hourly re-hash](#drift-detection) mismatched |
| `Heartbeat` | Node to Ruralz Control | `activeDigest`, `lkgDigest`, `activeSigningKeyId`, `lkgSigningKeyId`, `schemaLevels`, `ready`, `draining`, `revocationSeq`, `revokedKeysServed`, counters per `rolloutId` | Feeds gates and Drift; three missed (target) mean disconnected |
| `HeartbeatReply` | Ruralz Control to Node | `promotion`, `clusterNodeCount`, `heartbeatInterval` | Level-triggered Last-Known-Good promotion |
| `TrustUpdate` | Ruralz Control to Node | `nonce`, root-signed `anchorSet`, `rootLinks`, and any `retirementRecords` | `Ack` or `Nack`; fenced only by `version` |
| `RevocationUpdate` | Ruralz Control to Node | `nonce`, `entries` (each signed with its sequence), `highWaterMark` (sequence, Cluster, `storeEpoch` and issue time, signed) | `Ack`, Node-signed; no entries means a mark-only update every 10 s (target); entries follow each other without a gap, and a gap is a degraded state the Node does not acknowledge |
| `RenewRequest`, `RenewResponse` | Both ways | `csr` keeping `node.id` and Cluster, and the Node's `proof` that it asks; `certificateChain`, or an `error` of `code` and `detail` | Forwarded to the leader; `RZ-CP-003` if revoked, and `RZ-CP-004` or `RZ-CP-014` to try again, as for a [`proof`](#enrollment-and-mtls) that does not verify |
| `Reconnect` | Ruralz Control to Node | `retryAfter`, `reason` (`drain`, `shed`, `rebalance`) | Redial with full jitter after `retryAfter` |

Revocations bypass the Revision digest, as pack 8.1 and 8.4 state ([Security and identity](08-security-and-identity.md#revocation)). The leader signs each entry with the Cluster's next revocation sequence; followers and relays forward entries and marks unchanged, so none can forge one. Nodes sign their `Ack`s: what a [regional relay](#what-the-leader-takes-from-a-relay) says of one counts at the leader only with that signature. The mark issued with an entry commits with it; the marks between entries never enter the Raft log, and each follower fetches them from the leader every 5 s (target) with a status-forwarding message of its own, as does a relay those of its Clusters. Entries that exceed one message go out in several updates under one mark, and a Node that reports a `revocationSeq` below the mark, in `Hello` or a `Heartbeat`, is sent the entries after it. A Node persists its entries and mark under `${RURALZ_DATA_DIR}` (pack 8.11), so a restart while detached keeps enforcing them.

A `Nack`'s `detail` is truncated to 4 KiB (target). The stream disables `ReadTimeout` and `WriteTimeout` and detects dead peers with HTTP/2 pings ([Tech stack](../engineering/01-tech-stack-and-libraries.md#library-catalog)).

On the wire, digests are `sha256:<64 hex>` strings, empty when a Node has none; a `nonce` and `lastNonce` are 16 bytes; `storeEpoch` and the anchor-set version are a `google.protobuf.Timestamp`, the anchor set's root signing time; `assignmentSeq`, `revocationSeq` and a Snapshot's `offset` and `totalBytes` are `uint64`; `schemaLevels` maps each apiVersion to the highest schema level the Node serves; `heartbeatInterval` and `retryAfter` are a `google.protobuf.Duration`; and `clusterNodeCount` is a `uint32` with presence, absent while Ruralz Control withholds it, so a Node keeps its last count only then, never on a published 0. The proto defines each field whose wire shape this section fixes.

Enrollment and renewal material is DER in `bytes` fields: `csr` is a PKCS #10 request; `certificateChain` a `repeated bytes` of certificates, leaf first; `serverCa` the 8091 server CA certificate, which the server also sends in its TLS chain, so a Node pins it by fingerprint; and `trustRoot` the first retained root's public key as a SubjectPublicKeyInfo. Each of the token's fingerprints is the SHA-256 of those DER bytes. `rootLinks` are the root links after it, in order, so a token minted before a root rotation still pins the chain. A Node client certificate names its Node in one URI, `urn:ruralz:node:<Cluster>:<node.id>`.

Every signed object travels as a `Signed` message of `payload`, `keyId` and `signature` ([Revision signing and verification](#revision-signing-and-verification)), whose bytes the receiver verifies before it parses `payload`. `Snapshot` and `Delta` carry the signed Revision record in `signature` and the signed `assignment`; they and `HeartbeatReply` carry the signed `promotion`. `EnrollResponse` and `TrustUpdate` carry the root-signed `anchorSet`, whose online keys are SubjectPublicKeyInfo DER with their key IDs and whose Plugin trust policy is JSON, and with it any root-signed [retirement record](#backup-restore-and-postgres). `RevocationUpdate` carries signed `entries`, each holding its [item](08-security-and-identity.md#revocation-items) in the REST API's form, and the signed `highWaterMark`; an `Ack` of a `RevocationUpdate` carries the Node's signature, a `Signed` over the `nonce` and the `sequence` of the mark, by its enrollment key. The `proof` of a `RenewRequest` is a `Signed` of that key too, over the SHA-256 digest of the `csr`, as `csrDigest`, and the `time` of asking.

A `Heartbeat` names the keys that signed the Node's active and Last-Known-Good Revisions in `activeSigningKeyId` and `lkgSigningKeyId`. Its counters per `rolloutId` are a map keyed by `rolloutId` of the request, 5xx and rejection counts since the Node activated that Rollout's Revision, cumulative, so a lost heartbeat loses no count. `revokedKeysServed` names each revoked IdP key, by `issuer` and `kid`, that the Node still sees in that issuer's JWKS.

An `Enroll` or `Stream` error is a connect error with one gRPC code per `RZ-CP` code: `Unauthenticated` for `RZ-CP-001`, `AlreadyExists` for `RZ-CP-002`, `PermissionDenied` for `RZ-CP-003`, and `Unavailable` for `RZ-CP-004` and `RZ-CP-010`. Its error detail message `ErrorDetail` holds `code`, the `RZ-CP` code, and `detail`.

A `Stream` message that lacks the forms above or exceeds a limit below is malformed: Ruralz Control ends the stream with `InvalidArgument` and no `RZ-CP` code. No replica therefore holds more of a Node, or forwards more to the leader, than these limits allow. Fields and messages a replica does not know are ignored, as a newer Node sends them, and a stream's end logs how many such messages it brought.

| Part | Limit |
|---|---|
| `Hello` | The first message, within 10 s of the stream's start (target), and the only `Hello`; `assignmentSeq` only with a `storeEpoch`; at most 64 `retirementRecords` (target) |
| `binaryVersion` | 64 bytes (target); a missing, longer or invalid one is not malformed and counts as the first release with `ruralz.control.v1` ([version skew](../engineering/04-release-versioning-and-compatibility.md#control-plane-and-data-plane-version-skew)) |
| `schemaLevels` | 16 apiVersions of at most 128 bytes each (target) |
| `Ack`, `Nack` | At most 16 that wait for the replica (target); in an `Ack`, 4 KiB of signed `payload` (target); in a `Nack`, a `code` of the `RZ-<AREA>-<NNN>` form, with only RZ-CFG-027 lacking a `nonce`. `signatureFailed` beside a code that is of no signature is not malformed and counts as not set |
| `Heartbeat` | Counters of at most 8 Rollouts, each ID at most 64 bytes (target); `revokedKeysServed` keeps its first 16 KiB (target), and the Node's status says that more was cut |
| `csr`, `proof` | A PKCS #10 request of at most 16 KiB (target), signed by the ECDSA P-256 key it holds; 4 KiB of signed `payload` (target) |

### Admission on 8091

Every stream, and every request to the [Plugin pull relay](#plugin-pull-relay), passes one check of its Node certificate against the replica's committed state. A stream passes it again whenever the Node's record, its Cluster or a restore changes, so a revoked Node loses its stream on every replica within 1 s (target), also one that reads nothing.

| The Node certificate | Answer |
|---|---|
| None | `RZ-CP-003` |
| Expired, or not issued by the Node CA | The TLS handshake fails, without a code. One that expires on an open connection is refused with `RZ-CP-003`; a stream then ends with a `Reconnect` instead when the Node holds a renewed certificate |
| Names a revoked Node, another Cluster than the Node's record, or a Cluster whose `spec.environment` changed since the Node enrolled | `RZ-CP-003` |
| Names a Node without a record, or has a serial number the record does not list | `RZ-CP-003`. A replica that has applied no audit entry from at least 1 minute (target) after the certificate was issued may only lag behind: there a stream waits up to 5 s (target) for the record and then gets `RZ-CP-004` |
| Was issued before a [restore](#backup-restore-and-postgres) | `RZ-CP-003`; with an operator-supplied revocation list only for the Nodes and serial numbers it names |
| Any, in a deployment that a [retirement record](#backup-restore-and-postgres) names | `RZ-CP-004` |
| One of a Cluster that a [regional relay](#the-clusters-of-a-relay) does not serve, and every one before the relay has a state | `RZ-CP-004`, since the relay cannot judge the Node |

The handshake tells a Node no code, so one whose certificate expired leaves it out and learns from `RZ-CP-003` that it has to enroll again. A replica verifies Node certificates with the Node CA its Control Store holds, which a joined replica takes as soon as it received it.

A Node that presents a retirement record of this very deployment [retires](#a-retired-deployment) the replica it dialed.

A `node.id` has one stream across all replicas, and the newest wins. The older stream ends with `RZ-CP-002`: at once on the same replica, and within one report to the leader, 5 s (target), on another. A Node that lost its stream unnoticed, or that hands over to a new `ruralzd` in a [Zero-Downtime Upgrade](../operations/02-zero-downtime-upgrades-and-hot-reload.md), thus never waits for its old one, and it stays connected throughout when it dials again within three heartbeats. Two hosts that share a copied identity would end each other's streams forever, so after 3 takeovers within 10 minutes (target) of streams that were alive and not draining, newer ones get `RZ-CP-002` while the held one lives.

### Enrollment and mTLS

*Figure 4: Enrollment and first delivery.*

```mermaid
sequenceDiagram
    autonumber
    participant Op as Operator or provisioning job
    participant CT as Ruralz Control
    participant N as New Node
    Op->>CT: ruralz node token for Cluster prod-eu-west
    CT-->>Op: one-time token with server CA and trust root fingerprints
    Op->>N: RURALZ_CONFIG and RURALZ_ENROLLMENT_TOKEN_FILE
    N->>N: generate node.id and key pair locally
    N->>CT: Enroll with token and CSR on 8091, server CA pinned
    CT->>CT: leader checks the token hash, quota and cap, consumes, signs, audits
    CT-->>N: EnrollResponse with certificate and root-signed anchor set
    N->>N: check trust root, persist identity under RURALZ_DATA_DIR/identity
    N->>CT: Stream over mTLS, Hello with no active digest
    CT-->>N: Snapshot of the Cluster's current assignment
    N-->>CT: Ack, Node becomes ready
```

`ruralz node token` issues a one-time token for one Cluster, valid 1 hour (target), of which Ruralz Control stores only a hash, embedding SHA-256 fingerprints of the 8091 server CA and trust root, so the first dial is pinned. The token is a secret, never in a Bundle; the Node reads it from `RURALZ_ENROLLMENT_TOKEN_FILE` and dials the `RURALZ_CONFIG` address ([Node process configuration](#node-process-configuration)), until `${RURALZ_DATA_DIR}/identity/` holds a valid identity; when Ruralz Control refuses that identity with `RZ-CP-003`, the Node re-enrolls in the background while it keeps serving. Private keys never leave the Node.

A minted token is `rznode1.` followed by the unpadded base64url of the RFC 8785 canonical JSON of these members, at most 4 KiB (target):

| Member | Holds |
|---|---|
| `id` | The token's ULID, which the audit log names |
| `secret` | 32 random bytes in base64 |
| `cluster` | The Cluster it admits one Node into |
| `serverCaSha256` | The fingerprint of the 8091 server CA, `sha256:<64 hex>` |
| `trustRootSha256` | The fingerprint of the newest trust root at minting, `sha256:<64 hex>` |
| `expires` | Its end, an RFC 3339 time in UTC with whole seconds |

A reader accepts only this one text of a token, apart from white space around it. Ruralz Control stores the SHA-256 of the whole text under the `id`, and a follower forwards only these two, so only the replica that minted a token and the one a Node presents it to ever see it.

`POST /api/v1/enrollment-tokens` mints a token for the request's `cluster` and answers it once, with its `id`, `expires` and both fingerprints. Before the deployment accepted its first anchor set it answers `RZ-CP-014`, as a Node could verify nothing. Once the Cluster used its `enrollment.mintingQuota`, which counts the tokens of the last hour, used or not, or holds as many Nodes as its `enrollment.nodeCap`, it answers `RZ-CP-010` with `Retry-After`.

An enrolled `node.id` is rejected (`RZ-CP-002`). `Enroll` has a rate limit and a lockout after 10 failures in 10 minutes (target), both keyed by the source address, an IPv6 address by its /64, together with the token's Cluster, so Nodes of one Cluster sharing an egress address never lock out another Cluster's, and a 16 KiB message cap. Certificates live 30 days (target) and renew at two thirds. `ruralz node revoke` closes the stream and refuses renewal, and the signed revocation feed carries it to every Node of the Cluster, as an entry for each unexpired certificate the Node was issued. For scale-out (P4), provisioning jobs mint tokens with a Cluster-scoped API token, under a minting quota and Node cap (OQ-control-plane-and-gitops-23).

Any replica takes an `Enroll`, and the leader decides it. The leader consumes an Enrollment token, records the Node with its Cluster, Environment, key fingerprint and certificate serial number, and audits `node.enrolled`, all in one Raft entry. The replica answers once its own Control Store holds that entry, for which it waits up to 5 s (target), so the Node's first `Hello` to it finds the Node enrolled.

| `Enroll` with | Answer |
|---|---|
| A token that is not valid, expired or used | `RZ-CP-001`, with one text for all of them; it counts toward the lockout |
| A token this `node.id` used with this key | The certificate it was issued, again, so an answer lost on the way costs no token |
| A service account token of the account and Cluster this `node.id` enrolled with, and the key it enrolled with | The certificate it was issued, again, so an answer lost on the way costs no `node.id`; `RZ-CP-002` once the Node renewed it, was revoked or may no longer open a stream |
| A `nodeId` that is no ULID, or an unusable `csr` | `RZ-CP-001`, outside the lockout |
| A Cluster at its `enrollment.nodeCap` | `RZ-CP-010` that names the cap, outside the lockout; the token stays usable. The Node asks again by the redial backoff, so it enrolls within a minute of the cap rising or of a Node leaving the count |
| An enrolled `node.id`, a revoked one included | `RZ-CP-002`; the token stays usable |
| More than 20 requests a second after a burst of 100 (target) from one source address, an IPv6 address by its /64, for one Cluster, or during the lockout | `RZ-CP-010`; the leader keeps the lockout for Enrollment tokens, and each replica one for the tokens it refuses itself, those of a wrong form and those of service accounts |
| A service account token while the replica verifies 64 others (target), or while the issuer's keys cannot be read | `RZ-CP-010`, outside the lockout |
| No leader, no accepted anchor set, a Cluster that is not defined, or a retired deployment | `RZ-CP-004`, outside the lockout; the token stays usable. The Node asks again by the redial backoff, so one that starts before its Cluster is defined, as the Nodes of a Helm release do, enrolls within a minute of it |

Nothing uses up the request of a service account: whoever passes it on could send it again at any time, and the leader has only that peer's word for the token. So a repeat changes nothing: no certificate, no record, no audit entry and no place under the cap. The Node's record keeps the certificate of such an Enrollment for the repeats until the first renewal, which shows that it arrived, and from then on only renewals change which certificates the record lists. They never drop the one that the Node presents. A record without that certificate, as a Control Store version without regional relays writes it, gets exactly one more: while it lists one certificate alone, a repeat is issued another for the same key.

A Node counts toward `enrollment.nodeCap` while [admission](#admission-on-8091) would still take its newest certificate: one that is gone leaves the count when that expires, and one that has to enroll again under a new `node.id`, as after a restore, at once. The leader deletes the record 30 days (target) after the certificate expired, and tokens once they expired. `ruralz_control_enrollments_total` counts the Nodes it enrolled as `issued`, the `Enroll` requests refused anywhere as `rejected`, and those `ruralz node revoke` ended as `revoked`.

A renewal goes to the leader as an `Enroll` does: the leader checks the presented certificate as admission does, and lists the new serial number beside it, so both are good until the Node has changed over. It audits each renewal as `node.enrolled` and answers those of one stream at least 10 s apart (target).

The `csr` of a renewal proves the new key alone, and whoever passes the request on has the certificate that the Node presents. So the Node signs with the key of that certificate that it asks, and when: the `proof`. The leader refuses one that does not verify, whoever passed it on, and of a [regional relay](#what-the-leader-takes-from-a-relay) a request without one, or with one that is not newer than the last that it took for that certificate. Each is `RZ-CP-004`, so the Node keeps its identity and asks again, and the detail of a missing one says to run `ruralzd` 0.6.0 or newer, whose Nodes always send it, or to renew at an address of Ruralz Control itself. A replica renews an older Node without it.

A Kubernetes Node pod enrolls with its projected, audience-bound, short-lived service account token instead of a minted token, verified against its cluster's OIDC issuer, so no standing enrollment secret sits in the cluster ([Enrollment per topology](../operations/01-deployment-topologies.md#enrollment-per-topology)). Each `enrollment.serviceAccounts[]` entry of [process configuration](#process-configuration) admits such tokens into one Cluster: `cluster`, `issuer` (the OIDC issuer URL), `audience`, `subjects[]` (`NAMESPACE/NAME`) and an optional `caFile`. The pod's `RURALZ_ENROLLMENT_TOKEN_FILE` names its projected token, and the same projected volume carries a ConfigMap, written by the bootstrap Job, with the fingerprints of the 8091 server CA and the trust root, which pin the first dial as a minted token's do.

The Node reads those fingerprints from the files `serverCaSha256` and `trustRootSha256` beside the token, each `sha256:` and 64 lower-case hex digits. It reads all three files again for every attempt to enroll, from one state of the projected volume, since the kubelet renews the token and a rebuild changes the fingerprints. It never sends a service account token without both fingerprints, and never reads them beside a minted token, which carries its own. Both ends tell the two kinds apart by form: a service account token is a JWS compact token of three parts between dots, a minted token has two.

The replica that takes the request checks a service account token itself, in this order, so that a token no entry admits costs the issuer no request:

| Check | Rule |
|---|---|
| Form | At most 16 KiB (target); a header that names its key by `kid`, has no `crit`, and says RS256, ES256, ES384 or ES512, what an API server signs with, as it takes RSA and ECDSA keys ([source](https://kubernetes.io/docs/reference/command-line-tools-reference/kube-apiserver/)) |
| Entry | `iss` is the entry's `issuer`, `aud` holds its `audience`, and `sub`, `system:serviceaccount:NAMESPACE:NAME`, is one of its `subjects[]`. A token for several audiences that entries of two Clusters admit is refused |
| Time | `exp` and `nbf` hold with 60 s of clock skew, and `exp` lies at most 24 hours ahead, so a long-lived token never enrolls (target) |
| Signature | By the issuer's key of that `kid`, whose type and size fix the algorithm: RSA of 2,048 to 8,192 bits (target), or ECDSA on P-256, P-384 or P-521 |

The issuer's keys come by OpenID Connect discovery: the document at `.well-known/openid-configuration` below the `issuer`, which must name that issuer, then the key set at its `jwks_uri`, both over `https`, through the proxy `HTTPS_PROXY` names if any, without credentials and without following a redirect. An API server answers these requests only to service accounts by default ([source](https://kubernetes.io/docs/tasks/configure-pod-container/configure-service-account/#service-account-issuer-discovery)). For the cluster Ruralz Control itself runs in, the one whose issuer its own service account token names, it therefore asks that API server for `/openid/v1/jwks` as its own service account, verified against the CA bundle of that service account; no other server ever receives that credential.

A fetch takes at most 5 s, both requests included, and reads at most 1 MiB per document and 256 keys (target). Keys live for the response's `max-age` clamped to 5 minutes to 6 hours, or 1 hour without one or with `no-cache` (target); after half of that the next token has them fetched again, the old ones serving until they expire. A token that names an unknown key has them fetched again at most once every 30 s, so a rotated key works at once (target). A failed fetch is tried again after 5 s, or after the issuer's `Retry-After` of at most 5 minutes (target). Tokens that wait for one issuer share one fetch, and `caFile` is read for each.

`Enroll` answers a refused token with `RZ-CP-001` and gives the reason only to Ruralz Control's log; the failure counts toward the lockout of its source address, an IPv6 address by its /64, and the Cluster of the entry its claims match. When the issuer's keys cannot be read, `Enroll` answers `RZ-CP-010`, which the Node retries and which counts as no failure, so an unreachable issuer stops new Enrollments only and locks nobody out. The token never leaves the replica that checked it: the leader learns the Cluster, service account, Pod and issuer it proves, and enrolls the Node by them. One token enrolls every Node of its account while it is valid, so nothing is consumed; `enrollment.nodeCap` and the rate limit bound what a stolen one admits. The `node.enrolled` audit entry names the service account, its Pod and its issuer beside the source address.

### Snapshot, delta and version skew

Ruralz Control sends a `Delta` when the change encodes within 1 MiB (target), else a chunked `Snapshot`. No Rollout starts with a field, a value or a variable of an expression newer than the oldest Node serves (RZ-CFG-024, [Configuration model](02-configuration-model.md#version-skew)).

The base of a `Delta` is the Revision the Node reports as active, when this deployment recorded it; a `Delta` onto the same Revision has empty `ops` and carries new signatures only. A Node without an active Revision, or with one this deployment does not know, gets a `Snapshot`. So does one whose last `Delta` did not patch to the assigned digest, whose re-hash failed, or whose assignment an `operator` delivers again. Each replica computes a change once per pair of Revisions and shares it among its Nodes.

### Delivery and acknowledgment

A replica derives what a Node is owed from committed state alone, so every replica owes it the same: its Cluster's assignment, or the one its place in the [Rollout's plan](#rollout-plan-batches-and-gates) gives it, and none while a quarantine or the [restore hold](#backup-restore-and-postgres) lasts. An owed assignment goes out only when all of these hold:

1. The Node answered the `TrustUpdate` of a newer anchor set, which goes first and may bring the key that signed the rest. A Node that refuses it for good, or leaves it unanswered after 3 retries (target), gets configuration under the set it has.
2. The accepted anchor set lists the keys that signed the assignment and the Revision, when the Node holds that set. After an emergency removal, whatever the leader has not signed anew waits, promotions and revocations included.
3. The assignment is not below the highest one the Node reported or was sent.
4. The Node acknowledged the revocations of every credential the Revision holds.
5. [Fencing](#fencing-stale-replicas) lets the replica serve it.

An `Ack` or `Nack` answers the last configuration message by its `nonce`, also after the ACK timeout; one with another nonce is stale and changes nothing. An `Ack` that names another assignment than that message, or that precedes a Snapshot's last chunk, is malformed.

| The Node | Ruralz Control |
|---|---|
| Sends no answer within 60 s of the last byte (target) | Sends the then owed assignment under a new nonce. After 3 retries (target) the Node lags and is sent nothing until its next assignment or a re-delivery, but a late `Ack` still counts |
| Sends a transient `Nack`, or one without a class | Retries with backoff, without a limit; the Node lags once 4 minutes (target) passed since the assignment first went out |
| Sends a deterministic `Nack` | Sends that assignment no more; the Rollout decides ([gates](#rollout-plan-batches-and-gates)) |
| Refuses a `Delta` with RZ-CFG-027 | Sends a `Snapshot` at once; the `Nack` counts as transient, as the patch went wrong and not the Revision |
| Reports a failed re-hash | Sends a `Snapshot` of the owed assignment, although the Node acknowledged it |

The `RevocationUpdate`s have their own window of one. A stream's first one carries every entry after the Node's `revocationSeq`, and all updates of one reading of the feed go out under the mark it was read with before the feed is read again. An `Ack` counts when the key of the certificate the stream was opened with, or of one renewed on it, signed it. When it names a sequence below both the mark's and the last entry's, Ruralz Control sends what is missing again 10 s later (target), and without an `Ack` everything after 60 s (target). In the [restore hold](#backup-restore-and-postgres) neither entries nor marks go out: the feed may lack entries made after the backup, and a Node goes on enforcing what it holds, reporting `revocation_sequence_gap` as its mark ages.

### Node status

Each replica holds the status of the Nodes on its streams in memory: what the Node runs and reported, the assignment it is owed and how far that got, and its last `Nack`. It reports them to the leader over the status class. The leader merges the reports of all replicas, its own included, into one view that is never committed, which gates, Drift, `ruralz node list` and Ruralz Console read.

- What the leader acts on goes at once: a stream that opens or ends, an answer of the Node together with how far its assignment then got, a Node that lags, and a `Hello` that settled the assignment. That an assignment was sent and waits for its answer goes with the next aggregate, as do Heartbeats and acknowledged revocations.
- A report holds at most 56 KiB (target), and times travel as ages, so the replicas' clocks need not agree. Only the times of a `Nack` and of a failed re-hash are the ones that the reporting replica noted: they tell one failure from the next, so every later report and every new leader gives the same.
- A Node that opens another stream within three heartbeats stays connected since the first. The leader keeps that time and tells it to a replica that reports a later one. A replica keeps its own time when that is earlier, since an age grows while a message is on its way.
- A report that did not reach a leader is sent again after 1 s (target). One that waits for a silent replica gives up on it after 10 s ([Replica roles](#replica-roles)) and goes to the new leader, before that one counts its replica as lost.
- A new leader starts with an empty view, and each replica sends it every status once more.
- A replica or a regional relay that the leader has not heard from for 15 s (target) is lost: its Nodes are disconnected once they missed three heartbeats, unless another one reports their streams.
- The view knows of each Cluster since when it is whole: since the term's start, or since a replica that holds streams, or a relay of the Cluster, was last lost, came back, restarted or became fresh again. Gates and the reconnect grace of `clusterNodeCount` ([Replica roles](#replica-roles)) count from there, so a relay that comes and goes holds up no other Cluster than its own.
- A replica remembers up to 1,024 events and 20,000 ended streams for a leader (target) and drops the oldest; aggregates that a leader never got count in `ruralz_control_heartbeat_aggregates_dropped_total`.

The leader audits what did not verify: a `Nack` with `signatureFailed`, a deterministic one of RZ-CFG-033, and an `Ack` of revocations whose signature does not verify, as `signature.failed`; a `Nack` of RZ-CFG-027, a failed re-hash included, as `revision.rejected`. A transient RZ-CFG-033 without `signatureFailed` only means that a stale replica sent something older than the Node accepted. The leader gathers them for 10 s (target) into one entry for each Cluster, code and Revision, which counts them and names the first 5 Nodes (target), so a whole Cluster that refuses a Revision never floods the audit log. Each Cluster has 16 such entries of its own (target), so the reports of one Cluster never hide those of another. Past them, the leader counts the rest in one more entry for each of the two event types, which names the Cluster and the Nodes but no code or Revision. In `ruralz_control_nacks_total` it counts every `Nack`, a failed re-hash as a transient RZ-CFG-027.

`GET /api/v1/nodes` answers the enrolled Nodes, newest first, and narrows them to one `cluster` or one `state`. Each holds what its Enrollment recorded, the quarantine that keeps an assignment from it, and its status, which is missing until the Node was reported to the current leader. Its `state` is the first of these that applies:

| `state` | The Node |
|---|---|
| `revoked` | Was revoked |
| `expired` | Has to enroll again: its certificate expired unrenewed, a restore refuses it, or its Cluster moved to another Environment |
| `quarantined` | Is in quarantine ([Rollout plan, batches and gates](#rollout-plan-batches-and-gates)) |
| `disconnected` | Has no stream, or has not been reported to a new leader yet |
| `lagging` | Has not acknowledged its assignment within the ACK timeout and its retries |
| `connected` | Has a stream |

### Heartbeat and backpressure

Nodes heartbeat every 15 s (target); Ruralz Control MAY raise `heartbeatInterval` under load, never for active-set Nodes. A replica raises it in proportion to its streams above 5,000 (hypothesis), up to 60 s (target), except for the Nodes of a Cluster with an active Rollout. Any message counts as contact, and a stream without one for three intervals (target) ends with `RZ-CP-010`. Bounds:

1. One unacknowledged configuration message per Node, `TrustUpdate` included; a newer assignment replaces an unsent one. `RevocationUpdate` has its own window of one, so a pending Snapshot never delays a revocation.
2. Snapshot chunks of at most 1 MiB (target) and Deltas are encoded once and shared.
3. At most 32 concurrent Snapshots and 256 MiB in flight per replica (target); a Snapshot larger than that budget is admitted alone, never refused. Deltas have a budget of their own, 256 MiB (target), so they never wait for Snapshots. Nodes are admitted in the order they came, and give their place back with the last byte sent.
4. Messages cap at 2 MiB (target). Snapshot size check: the encoded Snapshot limit has no setting of its own; a Node's `totalBytes` limit derives from its configurable source size limit, never below the CLI default ([Restricted YAML profile](02-configuration-model.md#restricted-yaml-profile)), and `ruralz bundle build` and the builder reject a larger encoding with RZ-CFG-001, counting the [files the Revision pins](02-configuration-model.md#content-pinned-by-digest), so no Revision that Nodes would refuse passes CI or is recorded.
5. A per-stream send queue of 4 messages (target) keeps only the latest state: one each of revocations, `HeartbeatReply`, `RenewResponse` and configuration, sent in that order, a Snapshot one chunk at a time. A Node that takes no message within 60 s (target) loses its stream.
6. A per-replica token bucket on new streams, 200 a second after a burst of 500 (target), answers excess with `Reconnect` (`shed`), or `RZ-CP-010` once its `retryAfter` would pass 60 s (target).
7. Backoff with full jitter, base 1 s, cap 60 s (target).

A `Reconnect` names in `retryAfter` the least time to wait, to which the Node adds up to as much again. With `shed` it is 1 s (target) plus the time that the Nodes shed before take at the token bucket's rate. With `drain` and `rebalance` it is the time that the replica's own streams take at that rate, between 1 s and 60 s (target). A replica that stops sends every Node `drain` at once, before it hands over leadership, and does not wait for them.

A deployment targets 10,000 Nodes (target), a replica 5,000 streams and 20 Snapshots/s (hypothesis); paced to that capacity, a 10,000-Node Cluster's largest batch takes at most 5 minutes (target).

### The Node's side

The process that holds the data directory lock is the Node's only end of the Control Stream. It dials the `RURALZ_CONFIG` address directly: that address is process configuration, so neither the egress guard nor a proxy applies, and the Node judges certificates by its own clock. It takes a [regional relay](#what-a-node-checks) only when the relay's certificate names the Node's Cluster. Of two addresses, Planned (M4: Multi-region), it uses [one at a time](#a-second-address). A handover successor starts once it took the lock, with the identity read again.

| When | The Node |
|---|---|
| It starts | Waits up to 5 s (target) for a first delivery, and boots Last-Known-Good without one; once the wait ended, with a delivery or without, it is detached whenever no stream is established. A successor serves its predecessor's Revision and has the same 5 s (target) before it counts as detached |
| A stream opens | Sends `Hello`, then a `Heartbeat` at once, which Ruralz Control answers even when it has nothing to deliver. The stream is established from the first message the Node receives until it ends |
| Nothing arrives | Ends the stream after three heartbeat intervals without a message, never before 60 s (target). The time it takes to apply a message does not count |
| A stream ends or does not open | Dials again by the backoff of bound 7, which starts over once a stream lasted one heartbeat interval |
| `Reconnect` arrives | Dials after `retryAfter`, at most 5 minutes, plus a random wait of up to as much again, or of up to 1 s when that is longer (target) |
| SIGHUP arrives | Dials at once when detached, and tries at once to enroll when it has to |
| `HeartbeatReply` arrives | Takes the promotion, the Node count and the `heartbeatInterval`, held within 1 s and 5 minutes (target) |
| A Drain starts | Sends the answers that wait and a last `Heartbeat` with `draining`, ends the stream within 1 s (target), then releases the lock |

The Node takes one configuration message at a time, a waiting `TrustUpdate` first, since it brings the keys that sign what follows. A newer message replaces one that still waits, which gets no answer. An `Ack` or `Nack` goes only on the stream its message came on; after a lost stream the next `Hello` says as much. A `nonce` that is not 16 bytes, more than 16 answers waiting to be sent, or more than 4 `RevocationUpdate`s waiting to be applied (target) end the stream, and the Node ignores a message its version does not know.

| Refused | Answer |
|---|---|
| A Snapshot whose `totalBytes` is above the Node's source size limit | `Nack` RZ-CFG-001 at its first chunk, deterministic |
| A chunk that does not continue its Snapshot, a `Delta` whose `baseDigest` is not the active digest or whose `ops` do not apply, or content that does not hash to the assigned digest | `Nack` RZ-CFG-027, transient, and deterministic once the same Revision fails with it again |
| A `storeEpoch` and sequence pair below the highest accepted one or of another epoch than the accepted anchor set's, or an anchor set that is not newer than the accepted one | `Nack` RZ-CFG-033, transient, since a stale replica sends them |
| Any other signature, binding or trust failure | `Nack` RZ-CFG-033, deterministic; the Node also enrolls again when the root links do not reach the root that signed the anchor set, and when its Cluster's assignment names another Environment |
| Anything of a deployment a retirement record names | No answer: the Node ends the stream and keeps dialing the address |
| A Revision that fails the [validation gate](../operations/02-zero-downtime-upgrades-and-hot-reload.md#validation-gate) | `Nack` with the gate's code and class and its findings in `detail`; RZ-CFG-045 turns deterministic as RZ-CFG-027 does |

A delivery of the Revision the Node serves already, such as a re-sign, another Rollout or an assignment sent again, activates nothing: the Node keeps the new signed objects, starts counting for the new `rolloutId` and answers `Ack`. The pair of a verified delivery is saved before its Revision compiles, so a Node never goes back even when that Revision does not activate. A certificate, anchor set or pair that a full disk did not take applies all the same and is written again with each `Heartbeat`. After a crash between saving a pair and keeping its signed objects, `Hello` names the pair whose signed objects the Node holds, so Ruralz Control sends the newer ones again.

The Node enrolls when `identity/` holds no valid identity, when its certificate expired, when Ruralz Control answers a dial or a `RenewRequest` with `RZ-CP-003`, and in the two cases of the table above. It keeps serving, and keeps dialing with the identity it has. Each attempt reads the credential again and ends after 30 s (target), and attempts follow the redial backoff. The first Enrollment uses the `node.id` of the data directory, every later one and the attempt after an `RZ-CP-002` a new one with a new key pair. Until an attempt brings an identity, the next one repeats its `node.id` and key, so when only the answer was lost, the Node gets the certificate it was issued. A credential refused with `RZ-CP-001` is not offered again for 10 minutes, doubling to 1 hour (target), while its file is unchanged, so Nodes behind one address do not keep each other locked out, and a one-time token that already enrolled this Node never is.

A Node accepts an `EnrollResponse` only from the pinned server CA, with a certificate for its `node.id`, Cluster and key, a root chain that holds the root the token pins, and an anchor set the newest root of that chain signed. A chain that reaches the newest root the Node trusted before continues its trust: the anchor set must not go back, and the retirement records, the retired online keys and, in the same Cluster, the accepted pairs stay. A chain that ends at a root the Node saw replaced is refused. Any other chain starts from a root the operator chose with the token, and replaces the Node's trust.

Renewal uses a new key pair, and the Node signs the request with the key of the certificate that its stream presented. When no `RenewResponse` comes within 60 s (target), or one carries an error, the Node asks again by the redial backoff. An expired certificate is not presented, since a dial without one gets the `RZ-CP-003` that a TLS failure would hide.

A `TrustUpdate` may bring root links older than the root the Node's token pinned: those another root than the Node's newest one signed are skipped, and one its newest root signed must verify. A retirement record signed by a root the Node does not trust is logged and left out. A Node keeps the newest 32 retirement records and the newest 32 retired online keys (target).

A `RevocationUpdate` is verified, saved and enforced beside any configuration message, and the `Ack` is signed with the key of the certificate the stream presented. An update the Node cannot take gets no answer, so Ruralz Control sends it again. A `Heartbeat` names as many `revokedKeysServed` as fill half a message (target).

The Node pulls Plugin and policy artifacts and pinned content through the [Plugin pull relay](#plugin-pull-relay) at the address of its Control Stream, under the certificate and server CA it holds at that moment: one connection per pull, without registry credentials, redirects or a proxy ([OCI artifact](05-wasm-plugin-system.md#oci-artifact)).

### A second address

Planned (M4: Multi-region). `RURALZ_CONFIG=ruralz-control://relay.eu.shop.example:8091,control.shop.example:8091` names a second address, where the Node goes while the first serves it no Control Stream. The first is as a rule a [regional relay](#the-regional-relay) and the second the home Region's Ruralz Control; both belong to one deployment, whose server CA and trust root the Node pins. A Node without a second address stays detached while its first one is lost.

An address serves the Node when a stream there lasts one heartbeat interval, or when Ruralz Control refuses the Node itself with `RZ-CP-001`, `RZ-CP-002` or `RZ-CP-003`, as it would at the other address too. It fails the Node when no stream opens and when one ends sooner, whatever the reason: a `Reconnect` and `RZ-CP-010` count, so a Node that overloaded relays shed each time goes to the home Region as well, and so does one whose relay does not serve its Cluster. A short stream that the Node ended itself says nothing about the address, and the next attempt goes there again.

| When | The Node |
|---|---|
| The first address has failed it for 5 minutes, and for up to 2 minutes more by chance (target), from the first attempt that failed | Dials the second address, and logs that once, at WARN |
| It has a stream at the second address | Asks the first, 1 to 2 minutes (target) after it last failed or answered, whether it would keep a stream of the Node now: a `GET` of the base path of the [Plugin pull relay](#plugin-pull-relay) under the Node's certificate, which ends after 20 s (target) |
| The first address answers that it would | Ends its stream and dials the first address at once |
| The first address fails it again | Dials the second at once, and doubles the time before its next question, to at most 30 minutes (target). The time is 1 to 2 minutes again once the first address served it, and after a SIGHUP |
| The second address ends its stream or opens none | Dials it again when that stream served the Node, else the two addresses in turn, by the backoff of bound 7 |
| SIGHUP arrives | Asks the first address at once, or dials it at once when detached |

The calls of a Node that has no identity yet are attempts too: when the first address is lost, a new Node enrolls at the second after the same 5 to 7 minutes. A Node with an identity enrolls and pulls artifacts where its Control Stream is. A restarted Node starts with the first address, while a handover successor goes on where the lock holder was ([Handover protocol](../operations/02-zero-downtime-upgrades-and-hot-reload.md#handover-protocol)). A Node with a stream at either address is attached: `detached` and `ruralz_node_detached_seconds` say that it has none at all.

The Nodes of a Region that lost its relays thus come to the home Region over 2 minutes. 10,000 of them (target) open about 83 streams a second there, fewer than the 200 of bound 6, and ask their relays about 110 questions a second. The replicas of the home Region are sized for the Nodes of every Region ([Sizing defaults](../operations/01-deployment-topologies.md#sizing-defaults)).

## Multi-cluster and multi-region sync

A promotion converges every Cluster of an Environment on one Revision. Values never come from a Cluster (OQ-configuration-model-12, option (a)); Node-local values such as a regional State Store URL use `secretRef`. Clusters take one promotion at a time in lexical order, each after the previous reached `complete` (OQ-control-plane-and-gitops-4); a newer commit waits until the current promotion finishes or stops.

A Rollout ending `rolled-back` or `failed` stops its promotion, leaving a mixed Environment, not Drift; an `operator` may retry it, with new approval under `requireApproval`.

A retry goes on with the Clusters that lack the Revision, whoever retried may not approve it, and one that a newer change followed is refused with `RZ-CP-008`. A Cluster that serves the Revision already takes no Rollout. A promotion that waits says why in its record: a gate that is not satisfied (`RZ-CP-005`), another active Rollout in its next Cluster (`RZ-CP-009`), or Nodes there that serve a lower schema level than the Revision needs (RZ-CFG-024). The last of these stops it once a newer change is ready to promote. A new leader learns only from the replicas' reports which schema levels the Nodes serve, so a Revision that needs a higher level than the Cluster's last `complete` one also waits while enrolled Nodes may still be reconnecting, for the reconnect grace at most; a revert to one is refused with `RZ-CP-008` meanwhile.

A Cluster that an Environment gains takes the Revision of its last complete promotion, one Cluster at a time. When an Environment is deleted, its promotion under way stops, and one that waits never starts.

*Figure 5: Environments, Regions and Cells (one Cluster and its State Store).*

```mermaid
flowchart TB
    git["Git repository: Bundle and control directory"]
    subgraph ra["Region eu-west-1"]
        ctl["Ruralz Control: three Raft voters"]
        subgraph c1["Cell: Cluster staging-eu (Environment staging)"]
            n1["Nodes"]
            ss1["State Store"]
        end
        subgraph c2["Cell: Cluster prod-eu-west (Environment prod)"]
            n2["Nodes"]
            ss2["State Store"]
        end
    end
    subgraph rb["Region us-east-1"]
        rctl["Regional Ruralz Control relay, Planned (M4: Multi-region)"]
        subgraph c3["Cell: Cluster prod-us-east (Environment prod)"]
            n3["Nodes"]
            ss3["State Store"]
        end
    end
    git -.->|"fetch"| ctl
    n1 -.->|"Control Stream 8091"| ctl
    n2 -.->|"Control Stream 8091"| ctl
    n3 -.->|"Control Stream, direct before Planned (M4: Multi-region)"| ctl
    n3 -.->|"Control Stream 8091, Planned (M4: Multi-region)"| rctl
    rctl -.->|"8092, relay role: feed, fetch, status"| ctl
    n1 --> ss1
    n2 --> ss2
    n3 --> ss3
```

Cross-Region latency slows Rollouts, never requests (pack 8.13); Raft voters SHOULD share a Region.

Nodes of another Region reach Ruralz Control by a [regional relay](#the-regional-relay) there, Planned (M4: Multi-region), or dial the home Region themselves. Nodes whose relays are all lost stay detached, or turn to the home Region when that is their [second address](#a-second-address).

### The regional relay

A regional Ruralz Control, Planned (M4: Multi-region), is a read-only relay: `ruralz-control` on a host of another Region, which serves the Nodes there from what the home Region decided. It has no signing key, no key of a CA, no key-encryption key and no Control Store of its own, and it never leads. One replica at a time [feeds](#relay-feed) it the state of its Clusters, which it holds in memory. Over that it runs the services that a follower runs for its Nodes, and what a leader decides goes to the leader, through a replica. Nodes verify every signature end to end, so a relay can hold configuration back and never change it ([Regional relays](08-security-and-identity.md#regional-relays)).

| Port | On a relay |
|---|---|
| 8091 | Control Streams, Enrollment and the [Plugin pull relay](#plugin-pull-relay), with a cache and `registries[]` of its own |
| 9902 | Probes, metrics and profiles, as on a replica |
| 8090, 8092 and 8093 | Closed. A relay has no REST API, no Ruralz Console and no conversion webhook, and it dials 8092 of the replicas without serving it |

An `admin` makes a join token for it and [joins it](#certificates-and-replica-join) like a replica. `ruralz control join` learns from the token that it joins a relay and writes the role into the data directory, and `ruralz control serve` runs what the directory says.

A deployment has at most 64 relays (target). Several may advertise one address, as those behind one load balancer do. No relay is a member or votes, so no majority counts one. `replicas.list`, `replicas.health` and Ruralz Console show the relays apart from the replicas, each with its Clusters, its version, its progress and its newest report; a configuration that differs from the leader's is normal for them.

| Matter | On a relay |
|---|---|
| State | In memory alone, so a relay that starts needs the home Region once before it serves, as its Nodes can do without it meanwhile. One that lost the home Region goes on serving what it has |
| Staleness | The [rule](#fencing-stale-replicas) of a replica, by the [age of its state](#the-age-of-a-relays-state): a stale relay serves only Nodes without an active digest, and after 30 s (target) it sends them all elsewhere |
| Certificates | The one for 8092, and one for 8091 that names the host of the address it advertised and the Clusters that it serves. The leader issues both by the relay's record, whatever the request says, and the relay renews each at two thirds of its validity. One whose peer certificate ended, as after 90 days (target) without the home Region, joins anew |
| `/readyz` | 200 once the relay has its first whole state and its 8091 certificate, and after that as on a replica. Until then the `detail` of `control_store_loading` says what it waits for, and which replica at which address said what. The port answers from the start: every call gets `RZ-CP-004`, or 503, so a Node keeps its identity and tries again |
| Stop | SIGTERM fails `/readyz` and sends the Nodes away with `Reconnect` (`drain`), then the relay ends. It has nothing to hand over |
| Removal | `DELETE /api/v1/replicas/{serverId}` takes the record away and revokes the server ID, without the rules on a majority ([Removing a voter](#removing-a-voter)). As soon as a replica tells the relay, it sends its Nodes away and exits 1, and each later start exits 2 |
| Halt | Under the [upgrade rules](../engineering/04-release-versioning-and-compatibility.md#ruralz-control-upgrades), after a [lost history](#a-lost-history) and after its removal a relay stops serving, as a replica does |
| Data directory | The role and identity, keys and certificates, the cache of the pull relay, the content that it fetched, each object until its state names it no more, and [what it knows of the replicas](#who-answers-a-relay). A relay whose disk was lost joins anew, and an `admin` removes the lost one |

#### The Clusters of a relay

A join token names between 1 and 100 Clusters (target), each defined and none twice, and so does the record that the join makes of the relay. The record decides, at every replica and at the leader, at once and for each request. `relay.clusters[]` in the [process configuration](#process-configuration) of the relay narrows it: the relay serves the Clusters that both name, and without the setting all those of its record. A changed setting opens the feed anew and has the leader issue another 8091 certificate, and until the new state is whole the relay serves from the one that it has.

An `admin` changes the record with [`ruralz control allow`](../reference/01-cli-and-api-surface.md#ruralz-control-replica-verbs) or `POST /api/v1/replicas/{serverId}/allow`, and the relay needs neither another join nor a restart. The request names every Cluster that the relay may serve from then on, as a token does, but one that the relay keeps need not be defined any more. One entry holds the change and its audit entry, `control.replica.changed`, with the Clusters before and after. Of two changes at the same time the later one stands.

| The record | What follows |
|---|---|
| Gains a Cluster | The relay gets its state, as a [whole state](#relay-feed), and an 8091 certificate that names it. From then on it serves the Nodes of that Cluster |
| Loses a Cluster | From that entry on the leader takes nothing for it from the relay, and from the relay's next report on it counts those Nodes as not connected there. The relay gets a whole state without the Cluster, ends the streams of its Nodes with `RZ-CP-004`, and gets a certificate without it. Those Nodes go to another address |

What a relay does about a Cluster that `relay.clusters[]` names and the record lacks depends on when it learns of it:

| When | The relay |
|---|---|
| At a start | Does not become ready, and `/readyz` says which Cluster it is. It goes on once the record has it, or the file names it no more |
| On a reload | Refuses the file like an invalid one and keeps its settings. It reads the file again when the record changes |
| When the record changes | Goes on with the Clusters that both still name, and its log warns that the next start waits until the file is right. With none left it is not ready, and asks for no certificate |

So a new Cluster goes into the record first and then into the file, and one that the relay shall not serve any more leaves the file first.

A Node of a Cluster that the relay does not serve gets `RZ-CP-004`, and so does every Node while the relay has no state. It never gets `RZ-CP-003` then, for which a Node gives up its identity.

#### What a Node checks

The 8091 certificate of a relay names the relay in one URI SAN, `urn:ruralz:relay:<server ID>`, and each Cluster that the relay serves in another, `urn:ruralz:cluster:<name>`. That of a replica names neither. A Node takes a certificate that names a relay only when it names the Node's own Cluster too, on every connection: for its Control Stream, a pull, an `Enroll`, and the question whether an address [would serve it](#a-second-address).

A Node with a minted token knows its Cluster from the token. One with a service account token learns it from the answer to its `Enroll`, and then compares it with the certificate that the relay showed. A relay that does not name the Cluster is an address that does not serve the Node.

#### What a relay sees

One allowlist decides what of the Control Store reaches a relay, by record and by field. What nobody put on the list reaches none.

| Of | A relay gets |
|---|---|
| Its Clusters | The name and the spec of each, its delivery with the assignment, the promotion and the plan, its published Node count, its quarantines and re-deliveries, its revocation feed with the entries and the mark, and its Nodes: `node.id`, Environment, certificate serial numbers, and when they end or were revoked |
| The Environments of these Clusters | The recorded Revisions with their signatures, and the artifacts that they name |
| The deployment | The accepted anchor set, the chain of the trust root, the certificates of the three CAs, the restore hold, the last restore with its Node revocation list, the retirement records, the Control Store version, the replicas with their addresses, those about to join, the server IDs of removed ones, and when the newest audit entry was |
| The relay | Its own record |

It never gets a key, sealed or not, a hash of a token or a password, a user, a role binding, an audit entry, a Rollout with its approvals, a source, a build, or anything of another Cluster or relay. Content objects it gets by digest, and only those that a record of this list names as something for a Node: the form of a Revision, a file that the Revision pins and the plan of a delivery. Any other digest, such as that of a source tree, is answered like one that is not there. When a Cluster moves to another Environment, or the Clusters of the relay change, the relay gets a [whole state](#relay-feed) without what it may not see any more, and drops the content that it named.

#### What the leader takes from a relay

What a relay has to say goes to the leader through a replica, at the address of its feed if it can, and the replica passes it on with the identity in the relay's certificate. The leader believes the replica who the relay is, and nothing else. It reads the Clusters from the relay's record in the state on which it acts, and commits only while that record is unchanged, so nothing of a relay commits after its removal, or for a Cluster that the record lost.

| A relay sends | The leader takes it |
|---|---|
| An `Enroll` | For its Clusters. A minted token proves itself. That a service account token was good is the word of the relay alone, so an entry of the leader's own `enrollment.serviceAccounts[]` has to admit the same account of the same issuer into that Cluster. The lockout and the rate limit of relays are their own, so none uses up that of the replicas |
| A renewal | When the certificate and the Node's record both name one of its Clusters, and with the [`proof`](#enrollment-and-mtls) of the Node |
| A report on Nodes | For the Nodes whose records name one of its Clusters, whatever the report says of the Cluster: their status, heartbeats, ACKs and NACKs. What it says of any other Node changes nothing. A time more than an hour ahead of the leader's clock counts as none (target) |
| Which revocations a Node holds | As far as the Node signed it: the report carries the Node's `Ack` with the certificate whose key made it, each at most 4 KiB (target), and until the leader verified both the sequence before counts |
| A retirement record | When the trust root signed it |
| A question for the marks of the revocation feeds | It answers with those of its Clusters |
| Its own report, and a request for its own certificates | For the relay itself, whatever server ID they name |
| Anything else, such as what replicas alone send | Never |

For a Node of another Cluster the relay gets `RZ-CP-004`, so that Node would keep its token and its identity, and for what it may never ask `RZ-CP-007`. What the leader drops it counts by kind in `ruralz_control_feed_dropped_total`, and logs at most once a minute for each relay (target). The audit entry of an Enrollment or a renewal that came through a relay names it in its source: the address of the Node, then `through regional relay` and the server ID.

### Relay feed

The relay feed, Planned (M4: Multi-region), is the class `ruralz-feed` of 8092. It carries state and no log entries, so it is the same over Raft and under `postgres`. The relay opens one connection to one replica and says which Clusters it serves, its binary version and its position: the index and the storeEpoch up to which it has the state, with the digest of the entry there. The replica sends what the relay lacks, and after that each change once it has applied it.

| The position of the relay | What the replica sends |
|---|---|
| On the way that the replica itself came, at most 10,000 changes back (target) | What changed since, several changes of one record in one |
| None, or one of an earlier storeEpoch | The whole state |
| One that the replica does not remember, as after it installed a snapshot, or from when the relay could see something else, as before one of its Clusters moved to another Environment | The whole state |
| An index at which the replica applied another entry | The whole state, since the deployment [lost that history](#a-lost-history) and went on without it |
| One ahead of the replica | Nothing: it refuses, and says how far it is and how far the leader is |

- **Messages.** Each is complete up to an index that it names, also when nothing of it was for the relay, since an `Enroll` and a renewal wait for that index on the relay as on a replica. One message has at most 2 MiB, and the next one begins after 64 KiB (target).
- **A whole state** applies at once with its last message, or not at all. The relay serves from the one that it has until then.
- **A slow relay** makes nobody wait: what it does not read piles up nowhere, and once it lacks more changes than the replica remembers it gets the whole state.
- **Formats** follow the Control Store version. A message of a newer one or of an unknown kind [stops the relay](../engineering/04-release-versioning-and-compatibility.md#ruralz-control-upgrades) before anything of it applies.
- **Another replica.** A replica gives no feed while it is stale, and ends those that it has. The relay then goes to the next address at once, to each of them in an order of chance, so that the relays of a deployment spread, and to the one that it lost last. Once it got a feed at none, it goes to all of them again after 250 ms, doubled up to 5 s, with jitter (target).
- **Removal.** A replica that hears from a leader, is not behind the relay and has no record of it says that the deployment removed it, and the relay halts with `removed`. The same word of one that is behind tells nothing: it may not have read of the relay yet.

#### Who answers a relay

An address that a relay dials may lead to any replica. In Kubernetes a replica advertises a name that no other Region resolves, so there a load balancer, which passes TCP through to 8092 of all replicas, gives the relays one address for all of them. Who answers stands in the certificate: a relay takes one that the peer CA signed, that is good for a server now, and that names one replica, `urn:ruralz:replica:<server ID>`, whatever the name that it dialed ([Regional relays](08-security-and-identity.md#regional-relays)). Replicas that dial each other also check that name.

Each connection may so end at another replica, and nothing rests on two of them reaching the same one:

- A request to the leader goes to the address of the feed, and on to the next one where no connection opens. One that a replica may have passed on already goes to no other, and its caller decides whether to ask again. Without a feed it fails with `RZ-CP-004`.
- An object that the replica which answers does not have is asked for at the next address, and at all of them again after 250 ms, doubled up to 5 s (target). For what the state names the relay goes on so until it has it, and for a Node that waits for an object it begins no further round after 10 s (target).

The feed names the replicas of the deployment, those about to join and the server IDs of those that it removed, to every relay and whatever its Clusters are. A relay goes by that on every connection, also on those that are open when it changes:

| Who answers | What the relay does |
|---|---|
| A replica, or one about to join | Takes its feed |
| One that was removed | Refuses it, however old its own state is |
| One that the relay does not know | Refuses it, until it heard nothing of the deployment for 30 s (target), since all replicas may be others by then. A relay that never had a state takes it at once. The log names its server ID and its address once, at `warn`, and a state that does not name the replica that sent it ends its connection |

What it knows of the replicas and the position of its state outlast a restart of the relay, in `regional/known.json` of its data directory: a file of mode 0600, replaced whole at once when the replicas or the storeEpoch change, and otherwise when the relay stops and at most once a minute (target). A relay that starts goes by it from its first connection on, so a replica that was removed stays out, and so does a state from before its last one. Without a file that it can read it starts as on the first day, and its log says so.

One case is left. A replica that was removed while a relay was cut off is still one for that relay. Who holds its key and sits at an address that the relay dials can feed the relay until another replica answers it first, or until that certificate ends, 90 days after it was issued at the latest (target), since a connection ends with the certificate of its peer. [Regional relays](08-security-and-identity.md#regional-relays) says what such a feed can do.

#### The age of a relay's state

A relay judges itself by the [fencing rule](#fencing-stale-replicas), with the bound of its replica, one election timeout or the time of a lease, and with the age of its state: how long ago the replica heard from a leader when it sent that state. It measures the age with its own clock alone. The replica tells in a beat, eight times within the bound, how long ago its last contact with a leader was. The relay numbers its own messages on the connection, sends one as often, the first at once, and a beat returns the number of the last one that the replica had. The age counts from when the relay sent that one, plus what the replica told. A beat that waited, in the network, in a proxy or in a relay that stood still, so makes the state look no fresher than it is, and neither do several that arrive at once. One that returns no number, or one that the relay did not send on this connection, tells nothing.

The age is never too low, and too high by at most a round trip and the time between two beats. A relay whose replica hears from the leader is therefore fresh all the time with a round trip of up to half the bound, 500 ms over Raft (target). Before its first state it is stale.

#### A lost history

What a relay has was committed, so every leader has it too, unless the deployment lost it: somebody put back the files of an older database, or emptied data directories, and went on, which the [runbook](../operations/04-high-availability-and-disaster-recovery.md#a-control-store-in-postgresql) forbids. An older state brings back what was revoked since, so a relay takes one only once it is sure, and logs an error then. One replica, by the server ID of its certificate, has to say for 30 s (target), each time that it answers the relay, that it is behind the relay and its leader is too, in the same storeEpoch. Between two such answers at most 10 s count (target).

| What else comes up in that time | What it means |
|---|---|
| A feed, a leader that is as far as the relay, or any replica that is, also a stale one | The history is there: every replica starts over |
| Another answer of the same replica, a connection to it that breaks, one that does not open at the address which that replica advertises, or a leader that it cannot ask | That replica starts over, since it may only have lagged |
| A replica that does not answer | Nothing. The relay asks it as often as the others, so one that is cut off for a moment has its say, and one that is gone for good keeps no relay waiting: a leader has a majority or the database behind it, and with that all that such a replica can know |
| A replica of an earlier storeEpoch | Nothing, however long it says so. A [restore](#backup-restore-and-postgres) opens a later storeEpoch, so the deployment of that replica is over |

A relay that hears only from an earlier storeEpoch keeps its state and becomes stale. It keeps that position over a restart too, so to have it follow such a deployment after all an operator removes the relay and [joins it anew](#certificates-and-replica-join). A deployment that went on past the position of the relay has another entry there, which proves the loss, so the relay takes that state at once.

A relay that served from the lost state halts with `history_lost` when it takes the other one, since its streams and caches rest on what is gone. It serves the new state at its next start, which its service manager or Kubernetes makes.

## Drift detection

Drift is any difference between the digest or `/config/dump` a Node reports and the Revision assigned from its Environment's primary source (pack 11), evaluated on every heartbeat aggregate.

| Drift kind | Detected when | Reported as | Reconciliation |
|---|---|---|---|
| Laggard | Active digest differs from the assigned one beyond one ACK timeout | Drift screen, `ruralz node list`, metric | Re-delivery as a `Snapshot`, then quarantine and alert |
| Last-Known-Good | Differs from the promoted digest while the active digest matches | Drift screen, metric | Promotion on the next `HeartbeatReply`, then alert |
| Git divergence | The promoted Revision is not from the commit of the Cluster's last `complete` promotion: a revert or push | Drift screen with age, audit event, metric | Alert only, never reverted; severity rises after one hour (target) |
| Local tampering | A Node's hourly (target) re-hash of its active or Last-Known-Good form mismatches | `Nack` RZ-CFG-027, audit event | `Snapshot`; repeats quarantine |

The re-hash replaces a `/config/dump` comparison; operators inspect a Node with `ruralz node dump`. [Observability](10-observability.md) names metrics. The Drift screen also shows failed builds, schema skew (RZ-CFG-024), Nodes whose binary is outside the [version skew policy](../engineering/04-release-versioning-and-compatibility.md#control-plane-and-data-plane-version-skew), and replicas that apply another process configuration than the leader.

Drift leaves the Nodes that the Rollout under way delivers to, or reverts, to that Rollout. A laggard's assignment is delivered again once, one ACK timeout after the Node was seen on another Revision. The Node is quarantined when it still runs another one 4 ACK timeouts later, or 8 while the delivery goes unanswered, when it exhausts the retries of its assignment, or when it loses its stream each time it is sent (target). One that refuses its assignment is a laggard too, and its Drift gives the code of the NACK; a NACK of before a re-delivery counts no more.

A failed re-hash is answered with one `Snapshot`, and another failure within 24 hours quarantines the Node (target). A re-delivery, an operator's too, stands until the Node acknowledged its `Snapshot`, so each new stream sends that again. A Node that does not take it in 4 ACK timeouts is quarantined, whatever it runs (target). Each re-delivery and quarantine is audited, and during the [restore hold](#backup-restore-and-postgres) Drift is only reported.

Git divergence compares changes, not only digests: a revert to a Revision with the digest promoted last is none, while a push always is one. It lasts from the completion of the first Rollout that departed from the source, whose audit entry says so, until the change that the source promoted last is delivered again.

## Ruralz Console

Ruralz Console, at `/console` on 8090, calls only the public REST API, so RBAC is enforced server-side.

| Screen | Shows | Actions | View | Act |
|---|---|---|---|---|
| Overview | Environments, Clusters, Rollouts, Drift, replica health | None | viewer | None |
| Environments | Promotion chain; queued, mixed or stopped promotions; builds | Approve, reject, retry | viewer | approver, approve with step-up; retry: operator |
| Clusters | Strategy, promoted digest, Node count, conditions, history | Revert | viewer | operator, step-up |
| Nodes | Digests, version, schema level, readiness | Enrollment token, revoke; re-deliver, quarantine | viewer | security-admin; re-deliver, quarantine: operator |
| Revocations | Entries by type, sequence, mark age, cap use, `kid` still served | Add entry, remove `kid` entry | security-admin | security-admin, step-up |
| Revisions | Source, signing key, conditions, resources, diff impact | Compare | viewer | None |
| Rollouts | State, batches, ACKs, NACK codes, gates, held reverts, the Nodes that hold one back | Start, pause, resume, roll back; approve or reject a held revert | viewer | operator, start with step-up; approve: approver, step-up |
| Drift | Drift and related conditions | Re-deliver, quarantine | viewer | operator |
| Bundle editor | Files, live diagnostics, diff | Submit write-back | viewer | editor |
| Plugins | Digest, ABI, Phases, Capabilities, signatures | None | viewer | None |
| Audit log | Entries, chain verification | Export | auditor | auditor |
| Access | Users with their commit signing keys, role bindings, API tokens | Create, bind, register or remove a signing key, revoke | admin | admin |
| Settings | Sources, conversion webhook, anchor sets, keys, replicas and regional relays, Control Store version, restore hold, backups | Rotate key, upload anchor set or root link, join token of a replica or a relay, transfer leadership, remove voter or relay, finalize, confirm the restore hold, backup | viewer | admin; remove voter or relay, finalize, confirm: step-up; anchor set, root link: security-admin, step-up |

A user's navigation holds the screens their roles may read, and an address or a part of a screen beyond them says which role it needs. An action that their roles do not grant is left out or disabled with its reason, and so is one that the current state would refuse, such as removing the leader, so nobody learns it from a failure. The rules are the [operation registry's](#api-summary), through the OpenAPI document, and Ruralz Control enforces them on every request all the same.

Of the replicas and the Control Store, a `viewer` sees in Overview and Settings what `replicas.health` answers. Settings shows an `admin` also what only that role reads: peer addresses, log indexes, configuration digests, the conditions of a finalize, the backups and the restore a deployment came from. Overview sums up what other screens show in full, in parts that each read one operation, and shows a user the parts whose operation their roles grant.

### Using Ruralz Console

These rules hold on every screen:

| Subject | Rule |
|---|---|
| Enrollment | At `/console/enroll` an account's person redeems the enrollment token with a password of their own and sees the TOTP enrollment once, as a QR code, a key to type and a URI, before they sign in |
| Sign-in | With user, password and TOTP code, at the address that was asked for. A refusal names no failed factor and tells the lock that ten of them bring |
| Step-up | An operation that needs step-up names what it does and asks for a fresh TOTP code before it runs, and asks again when Ruralz Control refuses the code, since each works once, the one of the sign-in included |
| Idle sign-out | 30 minutes without input in any of the browser's tabs (target) sign the user out and revoke the session; the last 2 minutes are announced (target), and a browser opened again later finds the session over. The last 10 minutes of the session itself are announced too (target) |
| Addresses | An address names the screen, what is open in it and its filters, so it can be kept and passed on. A filter applies at once, and one with nothing to choose from is left out |
| Confirmation | An action that cannot be undone takes the typed name of what it acts on: deleting a user, revoking an API token or a Node, removing a replica, finalizing an upgrade. Rolling back takes the Cluster's name ([Rolling back in three steps](#rolling-back-in-three-steps)). Any other change is a form, or says what comes of it before it runs, and takes no typed name; only a pause acts at once |
| Refusals | A refusal stands where its action was asked for, with its code, its request ID, its diagnostics and, where `Retry-After` says so, when to try again. An answer that breaks off, or that is not Ruralz Control's though its status says success, is told as such and never taken for a result |
| Secrets | The enrollment token of an account or a Node, an API token, a join token and a TOTP secret appear once, where they were created, and the browser's storage holds none of them; the session cookie is out of scripts' reach |
| Fresh data | What changes by itself, as Rollouts, promotions, Drift, Nodes and the replicas' health, is read again every 10 s (target). After a change its list is read at once and again 1 s later, since a follower may trail the leader, and for 10 s a failure that may pass is tried again before it is shown (target). Any other such failure is tried again after 2 s, doubling to 60 s (target), or later when `Retry-After` says so, with the last answer still in view. A hidden tab reads nothing |
| Without a leader | While no replica leads (`RZ-CP-004`), a screen whose answers only the leader gives says so once, and that Nodes keep serving their active Revisions, above its last answer and the time that is from. What is open in it stays open, and it goes on by itself once a replica leads |
| Times | In the browser's time zone, with UTC as a hint, and as the distance from now on the server's clock, which each answer's `Date` header gives, since a browser's clock may be wrong. A time inside a reason is shown in the browser's time zone too |
| Digests | In their display form, `rev-<12 hex>` for a Revision and the first 12 digits for a commit, inside a reason too, with the full one to copy or as a hint |
| Display | The system's light or dark theme and its reduced motion, windows down to 320 pixels wide, every control by keyboard, and WCAG 2.2 AA contrast ([source](https://www.w3.org/TR/WCAG22/)). A table whose columns need more room than the window or its dialog has shows each row as a block |

### Delivery screens

What the screens that follow a change to its Nodes decide beyond the table of [Ruralz Console](#ruralz-console):

| Subject | Rule |
|---|---|
| Overview | The Environments stand in chain order, each with the Revision that all its Clusters completed last or "Mixed", its newest change and its open promotions. Of the Clusters it names those where a change was refused or stopped or whose Nodes all left, and of the Rollouts under way first those that wait for a person or go back. Drift is counted by severity and kind, with up to three places of each. A part shows ten rows until the user asks for more |
| Newest change | A list sums a change up by the first of its [conditions](02-configuration-model.md#status-conditions-in-the-crd-path) that does not hold, since those after it wait for that one; a page shows each with its reason. `Unknown` reads as not checked, never as a failure or a success |
| Authors | Every author of a change is marked as verified or not verified. The field managers of a [CRD source](#crd-sources) are named as such and never count as verified |
| Promotions | One that awaits an approval shows what its Revision changes in each Cluster, and one of definitions each new spec with the gates it relaxes. A decision names the digest that the user was shown. A stopped promotion that can be retried no more says why |
| Revisions | The list says where a signature is still missing, and a Revision's page names the signing key. The page also shows the resources in canonical form, the schema levels that the Revision needs of a Node, its exact content to download and the content that its resources pin by digest, with its size and the resources that pin it. A comparison takes each Revision from its own Environment, and the one before it where the user names no other |
| Starting a Rollout | A new Revision comes through its Environment's promotion, so the Rollouts screen starts a Rollout as Revert on a Cluster's page does: to a Revision that the Cluster completed before. It takes the step-up code and no typed name. The Revision served now, a tombstoned one and any while a Rollout is under way are disabled with the reason. The dialog says when the revert waits for another approver, which is certain only for a target older than the Revision replaced last, and a held revert opens as its `pending` Rollout |
| Pausing and resuming | A pause acts at once. Resume says what it decides: after too few Nodes, to go on with those connected now; after a gate, lagging Nodes or a NACK, to take the batches sent so far as passed; after an operator's pause, to go on where the Rollout was, and that it then fails if Ruralz Control reproduces what a Node refused |
| Rolling back | The dialog says that every Node receives the Revision before at once, and that the promotion the Rollout belongs to stops. Once a Rollout paused because that Revision is tombstoned (`RZ-CP-023`), rolling back is disabled with the reason |
| Rejecting a revert | Leads to the Rollouts of its Cluster, since the record of the rejected one is gone |
| Nodes that hold a Rollout back | The Rollout's page lists them with their batch, state, NACK code and reason, the worst first. The position of a finding in the rendered Revision is left out, since no file that a user knows has it |
| Restore hold | While it is in force, starting, resuming and rolling back a Rollout, Revert and a re-delivery are disabled with the reason |

### Bundle editor

The editor opens one Environment's Bundle at one commit of the tracked branch and submits through [write-back](#ruralz-console-write-back-and-other-sources):

| Subject | Rule |
|---|---|
| Unsubmitted edit | One for each Environment, in the page's memory alone. It outlasts a look at other screens and the end of the session, for the same user only. Signing out drops it and asks first, and the browser asks before it closes the page |
| Checks | A Bundle is checked when it is opened and each time typing pauses for 1 s (target). A finding leads to its place in the files, except one whose file is outside the Bundle, such as in `control/`. The diff is the one from the Environment's newest Revision. Checking the artifacts too is a button for an `editor`. A check and a submission wait at most 2 minutes for their answer (target) |
| Moved branch | The editor stays on the commit it read and says when the branch has moved. "Take in the newest commit" moves the edit there: a file that the branch left alone stays edited, one that it changed in the same way no longer is, and one that it changed otherwise is contested until the user keeps their version or takes the branch's. Nothing is submitted while a file is contested |
| Text | A file keeps its line ends; one with mixed ends gets line feeds, which the editor says beforehand. It names the line of a character that a text field does not show |
| Other files | A file that is not UTF-8 text, holds a NUL or is larger than 8 MiB (target) is not edited in place, but downloaded, replaced, renamed or deleted |
| Submitting | The dialog lists the edited files, takes the commit message and says when the last check found errors. The pushed branch then stands above the files to copy. An edit of more than 8 MiB (target) is neither checked nor submitted |

### Fleet screens

What the screens of the Nodes and of what they run decide:

| Subject | Rule |
|---|---|
| Nodes | The list shows each Node's state, the Revision it runs, its Last-Known-Good where that is another one, its version, its readiness and the code of its NACK. A revoked or expired Node that is reported no more has no readiness, and any other that the current leader has no report of says so |
| A Node's page | What admitted the Node and when its certificate expires; what it runs, is assigned, acknowledged and refused; the requests it served with each Rollout's Revision; and the anchor set, the revocations and the revoked keys that it knows of |
| Enrolling a Node | The dialog offers the Clusters that the user may enroll a Node into. It shows the token once, with the settings that redeem it and the fingerprints of the server CA and the trust root that the Node's first connection accepts |
| Revoking a Node | Takes its typed `node.id`, since nothing takes a revocation back, and says that the Node serves on until someone stops it |
| Re-deliver and quarantine | Both ask first, on the Drift screen and on a Node's page, and say how a quarantine ends. A quarantine takes an optional reason |
| Drift | Every entry says what ends it. A Git divergence leads to the comparison of its two Revisions |
| Plugins | The screen shows the Plugins of one Revision: the one that the Environment's first Cluster with a `complete` Rollout completed last, before any the newest one, or another that the user chooses. It says when the Clusters have different ones. Each Plugin has its digest beside the tag, which decides nothing, its Capabilities with those of [High risk](05-wasm-plugin-system.md#deny-by-default) marked, and who signed it, why no signature was verified, or that none was checked |

### Security screens

What Revocations, Access and the Audit log decide:

| Subject | Rule |
|---|---|
| Revocation lists | Each Cluster's list has the age of its newest mark, flagged over 30 s (target), when the Nodes report `revocation_sequence_gap`; how full it is, flagged over 80% (target), once only `kid` entries still fit and once it is full; and the revoked keys that their issuers still serve |
| Adding an entry | The form says what each type refuses and until when, and what is wrong with a value before it asks for the code. It takes a time as seconds since 1970, in RFC 3339 or as `openssl` prints it, suggests the issuers of the entries in view, and lets a token's entry without `exp` last 24 hours (target). Where an entry refuses the credential for as long already, it names who added that one. An entry's row revokes the same credential in another Cluster |
| Removing an entry | Asks without a typed name, since the entry can be added again, and warns while connected Nodes still see the key in its issuer's JWKS |
| What keeps an entry from the Nodes | During the restore hold the screen says that no entry reaches a Node before the hold is confirmed. An entry that no online key can sign (`RZ-CP-014`) leads to Keys in Settings |
| Commit signing keys | An `admin` registers a user's key from an SSH line or an OpenPGP block, and a private key is refused before anything is sent. Removing one asks without a typed name, since it can be registered again. The list of users counts the keys of each |
| Actors in the Audit log | A user stands with their name alone and any other actor with its kind too, since a Kubernetes field manager chooses its own name and may take a user's. The filter takes a name with or without the kind. A change that names nobody, such as a deletion there, says so |

### Settings screen

What Settings decides about the sources, the keys and the backups:

| Subject | Rule |
|---|---|
| Sources | Each tracked branch shows what it holds, its newest commit and, while it cannot be fetched, since when and why. The definitions of each kind of source show whether their newest change is in force, in force but for what a promotion holds back, or refused with its diagnostics |
| Conversion webhook | Sources also shows each CustomResourceDefinition with its versions, the stored one, the webhook that it names and its [status](#conversion-webhook) in words, `named` as Working. What there is to know or to do stands above them, once for all that it is about |
| Restore hold | A `viewer` sees that it is in force. An `admin` sees what each Cluster continues with, what its other Nodes run, how many run nothing and what to settle first. The dialog names each Cluster whose Nodes run no Revision or several, or one that Ruralz Control does not hold and so can deliver to no other Node. It takes the step-up code and no typed name, since nothing has one, and says when another confirmation ended the hold before |
| Next anchor set | Keys shows what the next anchor set changes, gives its file with the `ruralz trust sign` command that signs it, and says when Ruralz Control can sign nothing. Of a signed file it shows, before the upload, which root signed it, whether it is newer than the accepted set, what it changes and which online key signs then; only Ruralz Control verifies it |
| Removing a stolen key | A form prepares the anchor set of an emergency removal: without the stolen keys and without `storeEpoch`, and with the earliest `compromisedSince`. It covers a held key, one that Nodes trust though Ruralz Control holds it no more, and one that an earlier set dropped. One key always stays to sign with |
| Backup | It goes on while the user looks at other screens, where a notice tells how it ended, and the browser asks before it closes the page. It fails after 5 minutes without a byte (target) and is saved only when it is whole, from its first line to its trailer. The page then asks to download the Node revocation list, `ruralz-control.revoked`, to keep beside it |

### Serving Ruralz Console

Every replica serves the files that `internal/console` embeds ([Ruralz Console assets](../engineering/02-repository-layout-and-conventions.md#ruralz-console-assets)) under `/console/` on 8090. It serves them without credentials, since they hold nothing of the deployment, and only to GET and HEAD. `/console` redirects to `/console/`. An address that names no file is a screen's, so the page answers it, unless its first segment is `assets` or a file name, which is a 404. Files under `assets/` have their content's hash in their names and are cached for a year as immutable, while the page is never stored, so a browser takes a new release at its next load.

| Header | Value | Refuses |
|---|---|---|
| `Content-Security-Policy` | `default-src`, `base-uri`, `form-action` and `frame-ancestors` `'none'`; `script-src`, `style-src`, `img-src` and `connect-src` `'self'`; `require-trusted-types-for 'script'` with `trusted-types 'none'` | Inline and foreign code, a request to another origin, a frame around the page and markup made from a string ([source](https://www.w3.org/TR/CSP3/)) ([source](https://www.w3.org/TR/trusted-types/)) |
| `X-Frame-Options` | `DENY` | The frame, in a browser without `frame-ancestors` |
| `X-Content-Type-Options` | `nosniff` | A file taken for another type |
| `Referrer-Policy` | `no-referrer` | An address of Ruralz Console sent to another site |
| `Cross-Origin-Opener-Policy`, `Cross-Origin-Resource-Policy` | `same-origin` | Another site's hold on the window or its use of the files |

### RBAC and SSO

Roles are built in and bound globally, per Environment or per Cluster; anything not granted is denied, and the Act column assigns actions. `operator`, `editor` and `security-admin` include `viewer`; `admin` includes those and `auditor`; no role includes `approver`. Names follow [Security and identity](08-security-and-identity.md), which keeps the audit log from `viewer`.

Approvers cannot approve a change they authored, committed, wrote back, pushed, started or requested (`RZ-CP-007`, audited); nobody edits their own bindings. Under `requireApproval`, [commit authorship](#commit-authorship) comes only from a verified commit signature whose key is registered to a Ruralz Console user, or from forge adapter merge metadata (OQ-control-plane-and-gitops-7). A commit without a verified signature needs two distinct approvers, so a spoofed email can neither grant nor block an approval.

Operators sign in with local accounts: PBKDF2-HMAC-SHA-256 at 600,000 iterations (target), passing gate G3 ([Tech stack](../engineering/01-tech-stack-and-libraries.md#fips-build)), lockout and TOTP, mandatory for `admin`, `security-admin` and `approver` (OQ-control-plane-and-gitops-21), with step-up for approvals, reverts, trust uploads, revocation entries, voter removal and Access changes. CI uses scoped, expiring API tokens. Sessions are same-site cookies with CSRF protection, lasting 8 hours (target), and Ruralz Console ends one after 30 idle minutes (target) ([Using Ruralz Console](#using-ruralz-console)). Replicas read roles and revocations from replicated state per request, applying revocations within 1 s (target). OIDC and SAML SSO is Planned (M5), per TB-6 (OQ-tech-stack-and-libraries-19), in the one build (P1).

## Control Store and high availability

The Control Store is embedded `hashicorp/raft` with `raft-boltdb/v2` on bbolt over mutual TLS on 8092, or a PostgreSQL database ([ADR-0006](../adr/0006-control-store-raft-boltdb.md)). `internal/controlstore` holds its contract and the deterministic state machine every driver applies; `internal/controlstore/raft` is the default driver, and `internal/controlstore/postgres` the [other one](#control-store-in-postgresql). This chapter describes Raft; where `postgres` differs, it says so.

| Data | Over Raft | In PostgreSQL | Backed up |
|---|---|---|---|
| Definitions, promotion and Rollout records, Revision metadata, ACK bitmaps, sequences, Enrollment records, token hashes, revocations, encrypted keys, users, bindings, unsealed audit entries | Raft log and snapshots | The same log and snapshots, in tables | Yes |
| Revision content, source trees, diffs, plans, sealed audit segments and pinned files | Content store, on a quorum before the referencing entry | A table, before the referencing entry, and the replicas that serve it | Yes |
| Heartbeat aggregates, stream state | Memory; rebuilt by resync | Memory; rebuilt by resync | No |

Followers fetch missing content objects, which self-verify, from the leader, then the other members. Records sit in buckets under keys, written with an optional precondition (absent, or a modify index), and each names the content objects it references, as a Rollout record names its plan: an object reaches a quorum of voters before the entry that first references it, else `RZ-CP-013`, and once no record references it, every replica deletes it, after any backup reading it. An entry stays under 1 MiB (target) and applies as a whole: an op that fails its precondition rejects the entry, which changes nothing.

The leader deletes expired sessions, API tokens and enrollment tokens, and the backup records past `audit.retentionDays`, in entries of at most 1,000 deletes (target), so a backlog of any size, such as a shortened retention leaves, clears.

### Fencing stale replicas

Assignments carry (`storeEpoch`, `assignmentSeq`) and promotions (`storeEpoch`, `promotionSeq`) inside the leader's signature. Sequences are per-Cluster counters signed before proposal; the FSM rejects an entry unless it is the current value plus one, so a deposed leader cannot commit. Nodes persist the highest accepted pair of each type under `${RURALZ_DATA_DIR}/identity/` and send a transient NACK, RZ-CFG-033, for a lower one; a rollback takes the next sequence. `storeEpoch` is the `version` of the anchor set that opened the epoch, accepted only from an accepted anchor set, so a new epoch resets sequences inflated by a stolen key. The FSM accepts an anchor set only above the accepted `version`: one whose `storeEpoch` equals its own `version` opens that epoch, any other must carry the current epoch, and before the first anchor set no assignment or promotion is accepted. Restores, Control Store moves, emergency removals and server CA replacements each open one. New and late Nodes inherit current entries (pack 8.2).

A rejected entry still commits and changes nothing; its proposer gets the stream's current pair back and re-signs at the next sequence. A new leader proposes nothing, and refuses writes with `RZ-CP-004`, until its `raft.Barrier()` applied every entry committed before its election.

A replica without word from a leader for one election timeout (hypothesis) is stale: it sends its last committed assignment only to Nodes with no active digest, answers others with nothing and `HeartbeatReply` with its last promotion, and exports a metric (`ruralz_control_leader_contact_age_seconds`). A leader counts as fresh, and a replica's leader contact is the latest of raft's last contact from a leader, the end of its own leadership and its start. After 30 s stale (target) it sends `Reconnect` (`rebalance`), to a Node without an active digest once that Node has its assignment or cannot get one here. Regional relays follow the same rule by the [age of their state](#the-age-of-a-relays-state).

### Sizing and failover

Production runs three voters, or five to survive two failures (target); etcd recommends odd sizes ([source](https://etcd.io/docs/v3.6/faq/)). hashicorp/raft defaults to 1000 ms heartbeat and election timeouts ([source](https://raw.githubusercontent.com/hashicorp/raft/main/config.go)), so failover takes about 1 to 2 s plus election round trips (hypothesis); etcd advises election timeouts of at least ten round trips ([source](https://etcd.io/docs/v3.6/tuning/)), hence one Region. Quorum loss stops writes, logins and Enrollment (`RZ-CP-004`, TB-11).

### Control Store in PostgreSQL

With `controlStore.driver: postgres`, Planned (M4: Multi-region), everything that Ruralz Control keeps lives in one PostgreSQL database, in the tables of a schema named `ruralz`: the log and the snapshots of the state machine, the content objects, the lease of the [leader](#leadership-on-postgresql), and what the replicas [tell each other](#letters-between-the-replicas). A deployment does under it whatever it does over Raft. What an operator sees differently:

| Matter | `raft` | `postgres` |
|---|---|---|
| Leader | The voters elect it | It holds the lease, a row of the database |
| What a write needs | A majority of the voters | The leader and the database, so one replica of any number is enough; the health answers a majority of 1 |
| A further replica | Joins with a one-time token | Starts with `ruralz control serve` on an empty data directory, with the process configuration, the database and the key-encryption key of the others. `ruralz control join` and the minting of a join token are refused for a replica with `RZ-CP-007`, and there are no pending members |
| Between the replicas | 8092, with peer certificates | The database |
| Regional relays, Planned (M4: Multi-region) | 8092 serves them beside the replicas | 8092 serves them alone: their classes, and a `Join` with the token of a relay. Each replica has a peer certificate for it, as over Raft |
| Removal of a replica | Refused for the leader, or when no majority would be left | Refused for the leader |
| A removed replica that starts again | Serves no Node with an active digest, since nobody lets it in | Halts with the reason `removed` |
| When a majority of the replicas is lost | Writes stop | The others go on |
| When the storage is away | Only the replica on the lost volume stops | Writes stop, as without a quorum; the replicas go on serving their Nodes |

**Connection.** `controlStore.postgres.urlFile` holds one connection URL, or the same as key=value pairs, of a PostgreSQL 15 or newer, in at most 64 KiB (target). The connection is encrypted, and the server's certificate and host name are checked, as `sslmode=verify-full` has it, unless the server is on the same machine: at a loopback address or a Unix socket. Every other string is refused at the start, and by a reload, which then keeps the settings it has. What the string leaves out comes from where PostgreSQL's own clients take it, the `PG*` environment variables and the files they name, under the same rules. No log, error, metric or diagnosis shows the password, or repeats what else the string holds. Of several hosts that a string names, the replica takes the one that accepts writes and passes over a standby.

A replica opens at most five connections (target): three for short transactions, one each for the loop that holds the lease and follows the log, for writing letters and for receiving them, which the server gives up after 3 s (target); and two that carry content and snapshots, given up once the database takes 30 s (target) for one step. A connection lives an hour and up to ten minutes more (target). Each sets up its session whatever the defaults of the server, the database and the user are: `synchronous_commit` is at least `on`, so what the driver writes lasts once the server says so, and `search_path` is empty. The driver depends on its session and on `LISTEN`, so the way to the server may lead through a connection pooler only in session mode. One in transaction mode is recognized, and the replica says so instead of serving.

**Schema.** The first replica creates the schema, its tables and the deployment in one transaction, under an advisory lock, so exactly one of several that start on an empty database does it. A database user without the right to create a schema is told the statement that somebody else has to run, `CREATE SCHEMA ruralz AUTHORIZATION` with its name, and a schema `ruralz` with other tables is refused. The schema has a version of its own. Until [finalize](#finalizing-an-upgrade) the replicas use that of the Control Store version in force, and the advance of both versions, with the statements that change the tables, is one transaction. A replica that finds a schema version above its binary's halts.

**Log and snapshots.** An entry of the state machine is a row of the log, with its index, its term and a digest over the whole log up to it. Every replica reads the log in order and applies it to a state machine of its own. After 8,192 entries or 64 MiB (target), and after each finalize, the leader writes a snapshot, in chunks of 1 MiB, and in the same transaction removes the entries that it covers, all but the newest 10,240 or 64 MiB (target) of them, so a replica that is a little behind needs no snapshot. A replica that starts reads the newest snapshot and the entries after it. Whoever reads sees a snapshot whole or not at all.

**Content.** An object is stored in chunks of 1 MiB before the entry that references it, else `RZ-CP-013`, and verified by its digest whenever it is read. Each replica also keeps what it serves in its data directory, as over Raft. Every 10 minutes (target) the leader removes the objects that no record has referenced for an hour (target), and none while it takes a backup. The 64 MiB/s of 8092 is no limit here.

**Waking up.** After an append the leader notifies the others with `NOTIFY`, and they read the log. Without a notification each looks every 2 s (target), so one that is lost costs that delay and nothing else.

**While the database is away** the replicas serve their Nodes from committed state under the same [rules](#fencing-stale-replicas) as without a Raft leader, writes answer `RZ-CP-004`, and `/readyz` keeps saying `ready`. A replica tries again after 100 ms, and then after up to twice as long each time, 5 s at most (target), half of it at random. It needs no restart once the database is back. One that starts meanwhile [waits for it](#readiness-on-port-9902), not ready.

### Leadership on PostgreSQL

One row holds the lease: who leads, in which term, and until when, all by the clock of the database. The leader renews it every 2 s, and it expires 10 s after the last renewal (target). A replica that finds it expired or released takes it and raises the term, so another replica leads 8 to 10 s after a leader was lost. The leader itself counts from the moment before it sent its last good renewal, by its own monotonic clock, and stops leading after 8 s (target): 2 s before anybody else can take the lease, whatever became of its connection. Then it loses its leader services as a deposed Raft leader does.

The clock of the database may be set, or be that of another server after a failover. Set back, it would have a lease outlast its holder by as much, so a replica also takes a lease that it saw without a renewal for its whole time by the replica's own clock. Set forward, it ends the lease early: another replica may take it at once, and the former leader learns of that with its next transaction, which changes nothing.

A new leader proposes nothing, and refuses writes with `RZ-CP-004`, until it applied every entry that the log held when it took the lease. A leader that stops releases the lease, so the next one need not wait for its end. [Leadership transfer](#leadership-transfer) names the next one, for which the released lease is reserved for 2 s (target); the replica that gave it up leaves it to the others for twice as long.

**Fencing.** An append is one transaction. It locks the lease row, checks that the term is still the leader's and that the log still ends where the leader left it, adds the entries after that, at most 64 in 4 MiB (target), and commits. The row stays locked until then, so no takeover comes in between, and no entry of a deposed leader is ever committed. The [sequence checks](#fencing-stale-replicas) of the state machine hold on top of that, as they do over Raft.

**A commit without an answer.** When the connection breaks at the `COMMIT`, the log says what became of the entries, and they are never appended a second time: the leader takes its lease again, reads the log and answers the callers by what it finds. Where it cannot do so while it leads, the caller gets `RZ-CP-004` with the words that it is not known whether the entry committed.

**A database that goes back in time.** A failover to a standby that lagged, or an old dump put back, gives the replicas a database that lacks what they applied. They must not split into two histories silently, so each replica keeps the index and the digest of the last entry it applied in its data directory, before anybody sees what the entry did. One that finds the log shorter than that, or another entry at that index, halts with the reason `database_diverged` and names the two ways on: bring back the server that holds the log, or restore a backup into an empty database. A failover loses nothing only where the server waits for a [synchronous standby](../operations/04-high-availability-and-disaster-recovery.md#a-control-store-in-postgresql). A replica with an empty data directory has nothing to compare.

**Members.** A replica has the server ID of its data directory, as over Raft, and the directory serves one process at a time. The leader takes a new one in with its first status report; one that gets the lease before anybody took it in takes itself in with its first entry. Either commits the membership and the audit entry `control.replica.joined` in one transaction, also for a replica that comes back under another address; the replica that begins a deployment joins nobody, so it alone leaves no such entry, as over Raft. Removing a replica revokes its server ID: it never leads again, and it halts as soon as it reads that. A replica in the place of a lost one starts on an empty data directory, gets a server ID of its own and is a further member, so the lost one still has to be [removed](#removing-a-voter).

**Halts.** Beside the reasons that both drivers have, a replica under `postgres` halts with `database_diverged`, with `removed`, and with `key_encryption_key` when its key-encryption key does not open the keys of the deployment, which it checks before it becomes a member and before it leads.

### Letters between the replicas

What the replicas tell each other under `postgres` passes through a table of the database: the status requests with their answers, and the forwarded requests and their answers as streams of bytes. Some of it may stand nowhere in the clear, since a forwarded request holds the credential of its caller, and whoever can write into a table must not speak for a replica. So every letter is sealed with AES-256-GCM, and only a holder of the key-encryption key can write one or open one.

| Part | Rule |
|---|---|
| Key | Each process that writes letters has a key of its own: HKDF-SHA-256 of the key-encryption key, with a label that nothing else uses, over the server ID and the ID of the process. That ID is a ULID above those of all earlier processes of the replica, and the replica keeps it in its data directory before it writes the first letter, so no two processes share a key |
| Nonce | The number of the letter, which the process counts in 64 bits, so none repeats under a key. 2^36 letters of 64 KiB each, 4 PiB, leave an attacker a chance of 2^-33 against the cipher; a process that writes 1 MiB every second needs 136 years for them |
| Additional data | Every field outside of the ciphertext, and the deployment: the format `ruralz.letter.v1`, the deployment, the process that the letter is for, the process and the server ID that it comes from, the ID of the key-encryption key, its type and the ID of the request or the stream, each behind its length in 8 bytes, then the number of the letter and its place in the stream |
| Ciphertext | The payload, how much more a stream may carry, and why it was broken off |

- **Drops.** A letter that does not open, that is for another process, whose number is not above the last one of its process, or whose replica has started again since is dropped before anything acts on it. So a letter that somebody takes out of the table and puts in again later, or twice, is heard once at most. The replica counts the dropped ones and logs the count, with the last of them, at most once a minute (target). A dropped letter ends no store: it costs its sender the wait for an answer.
- **Time.** A status request waits at most 10 s for a leader that is silent, as [over 8092](#replica-roles), and goes to the next one as soon as the lease names it, so two leaders may see it, as over Raft. Either side of an open stream says every 5 s (target) that it lives, and the other one breaks the stream off after 10 s without a word.
- **Bounds.** A process holds at most 1,024 letters that wait, and writes up to 256 of them, 1 MiB, in one transaction, so a Rollout to 10,000 Nodes costs no transaction for each `Ack`. A leader answers 64 status requests at a time, and a replica has at most 5,000 open streams, as many as [8092 takes connections](#port-limits), each with a window of 256 KiB in either direction (target). Letters that nobody took within a minute (target), as those to a replica that went away, are removed.
- **No traces.** The table is unlogged: what is in flight is worth nothing after a crash, so it never reaches the write-ahead log, a standby or a base backup, and its transactions wait for neither the disk nor a standby.
- **Replacing the key-encryption key.** A letter is sealed under the key that the leader names in its lease, where its writer holds that one, and an answer under the key of its request. So replicas that are given `previousKeyEncryptionKeyFile` one after another, and lose it again one after another, understand each other all the while; only a replica with the old key alone and one with the new key alone do not. A replica that still has the old key alone once the leader rewrapped the keys goes on, and halts with `key_encryption_key` only when it would have to lead; it does not start again with that key.

No replica has a signing key of its own: every one holds the key-encryption key, which already opens the CA keys, so a second key would protect nothing more. What the administrator of the database can do and cannot do is in [Security and identity](08-security-and-identity.md#the-database-of-a-control-store).

### Certificates and replica join

| Certificate | Issuer | Lifetime |
|---|---|---|
| Node client, naming `node.id` and Cluster | Node CA | 30 days (target) |
| 8091 server | Server CA, pinned by tokens and anchor sets | 90 days (target) |
| 8092 peer of a replica | Peer CA | 90 days (target) |
| Regional relay, Planned (M4: Multi-region) | Peer CA, with the role `relay`, for 8092; server CA, naming its Clusters, for 8091 | 90 days (target) |
| 8090 TLS | Server CA, or the operator's `api.tlsCertFile` | 90 days (target), or the operator's choice |
| 8093 server | Server CA, which the CRDs name in `caBundle` | 90 days (target) |

8092 rejects Node CA certificates, and 8091 peer certificates. A peer certificate names its role and server ID in one URI SAN, `urn:ruralz:replica:<server ID>`, or `urn:ruralz:relay:<server ID>` for a relay, Planned (M4: Multi-region), beside its advertised host; a certificate without exactly one such SAN opens no class. CA keys are encrypted in the Control Store under the key-encryption key, whichever `signer.driver` holds the online key. `ruralz control serve` on an empty Control Store generates the CAs or loads supplied ones; `ruralz control join` redeems a one-time `admin` token in `Join`, and the leader signs the replica's certificate and records a pending member. The leader adds it as a non-voter on its first 8092 connection, its first status report, and promotes it to voter once a report's applied index reaches the leader's commit index, so quorum never counts a stopped replica. Every replica reports to the leader over the status-forwarding class every 5 s (target), at start, when the leader changes and after a forced snapshot. Every replica refuses a revoked server ID on 8092; once it knows the membership, it also refuses one that is neither a member nor pending, while a replica that joined admits any unrevoked replica certificate until the leader's state reaches it. Under `postgres` no replica joins: the database's credentials and the key-encryption key admit one ([Leadership on PostgreSQL](#leadership-on-postgresql)), which the leader gives its certificates as here, that for 8092 among them, since [regional relays](#the-regional-relay) dial it.

Every certificate here is ECDSA P-256, the CAs valid 10 years (target). A replica's data directory, `RURALZ_DATA_DIR`, holds beside the Control Store its server ID, a ULID, in `server-id`; its advertised peer address in `advertise`; the peer a joined replica reports to until it knows the leader in `join-peer`; the role `relay` of a regional relay in `role`; its local keys and certificates in `peer/`, with the peer CA, `server/`, `api/` and `webhook/`, each key a PKCS #8 file readable only by its user that never leaves the host; and in `git/` the tracked branches a leader fetched, which any leader fetches anew. Under `postgres` a replica has no `join-peer`; `postgres/` holds how far the replica applied the log, and a lock, and `content/` the objects that it serves. The first `serve` of an empty data directory needs `RURALZ_ADVERTISE`, generates its server ID and, as the first leader, generates the three CAs or loads those `ca.*` names, each committed with its audit entry `control.ca.created`, then issues its own certificates; later serves read the server ID and the address from the data directory, whose peer certificate must name them.

A deployment is new as long as its Control Store lacks a CA, unless a restore made it, so a first `serve` that stopped earlier is continued by the next under the same server ID. The leader stores the [bootstrap credential](#bootstrap-credential) before it creates the CAs, so a deployment with certificates always has one. `serve` refuses a data directory it could only turn into a second deployment: one that a join left incomplete, that holds a Control Store or a join without its server ID, a peer certificate without a Control Store, or a Control Store naming other replicas without a peer certificate. Under `postgres` the database says whether there is a deployment, so a `serve` on an empty data directory never starts a second one; it refuses a directory that holds anything of a replica over Raft, or a place in the log without a server ID, as `serve` over Raft refuses one that holds `postgres/`. `ruralz control join` refuses one that holds a server ID, a peer certificate or a Control Store. The `role` of a directory is for good: `serve` refuses one of a relay that holds a Control Store, or whose join left it incomplete.

The leader issues each replica's 8092 peer certificate, its 8091 server certificate and, without `api.tlsCertFile`, its 8090 certificate, for keys the replica generated, naming the address the membership records for it, never one the replica asks for. A replica renews each at two thirds of its validity over the status-forwarding class, the leader its own directly.

The 8090 certificate of a replica whose address is one of the Helm chart names two more hosts: `<release>-control-api.<namespace>.svc`, the Service that leads to 8090, and `localhost`, where `kubectl port-forward` serves it. The leader takes the first from the recorded address too, and leaves out a name that the name constraints of a supplied server CA do not permit, since clients would refuse such a certificate whatever name they call. A replica whose certificate lacks one of the others, as one that a leader of an earlier release issued does, keeps serving it and asks for another as soon as the leader is of its own release or a later one. It accepts one without them only when it has none or its own is due for renewal.

A replica that serves the [conversion webhook](#conversion-webhook) has a fourth certificate, for `<release>-control-webhook.<namespace>.svc`, the name by which the API server calls it. The leader takes that name from the replica's recorded address too, and refuses the request of a replica whose address is not one of the Helm chart. A replica that has none asks at its next start, so a deployment made by an earlier release needs no step of an operator. It asks for this certificate apart from the others, because a leader of an earlier release does not know it; the replica asks again until the leader does. Until then every handshake on 8093 fails, and no definition names the webhook.

A join token is `rzjoin1.` followed by the base64url of a JSON object holding its `id`, a 32-byte `secret`, the `peer` to dial, the `peerCa` fingerprint `sha256:<hex>` that pins the dial, its `expires` time and, for a regional relay, the `role` `relay` and its `clusters`: one use within 1 hour (target), stored as the secret's SHA-256 hash, its minting audited in the same entry. `Join` carries one request and one answer, each a 4-byte big-endian length and at most 16 KiB (target) of JSON: the request holds the `token`, a `csr` and the replica's `advertise` address, the answer the `serverId`, the `certificateChain`, leaf first, and the `peerCa`. A follower answers `RZ-CP-004` naming the leader, which `ruralz control join` dials once more under the same pin. The leader refuses with `RZ-CP-007` a token that is not valid, expired or used, an unusable CSR or address, and an address a member or pending member holds, which an `admin` removes first; otherwise it assigns the server ID, consumes the token, records the pending member and audits `control.replica.joined`, in one entry.

A join for a [regional relay](#the-regional-relay), Planned (M4: Multi-region), differs in these points:

| Step | For a relay |
|---|---|
| The token | `POST /api/v1/replicas` takes `{"role": "relay", "clusters": ["NAME"]}`. Without a `role` the token is for a replica. A Cluster that is not defined is a 404; none, more than 100 (target) or one named twice is `RZ-CP-025`, and so is a token for a relay while the [Control Store version](#finalizing-an-upgrade) is older than the release that first has relays, or while there are 64 relays (target). The answer names the role and the Clusters |
| The dial | By the pin of the peer CA, not by the name, so `--peer` may be a load balancer before 8092 of the replicas. A follower passes the join on to the leader itself, since the relay may not reach the leader's own address |
| The address | `--advertise` is the `HOST:8091` that the Nodes dial. Another relay may have the same one |
| What the leader goes by | The record that the minting made of the token, whatever the token or the request says. It records the relay apart from the members, with its server ID, address, Clusters and the time, and audits `control.replica.joined` in the same entry |
| The answer | As for a replica, with a certificate that names a relay. `ruralz control join` writes nothing when it names anybody else, as that of a leader that reads no role of a token |

### Leadership transfer

SIGTERM or SIGINT first fails `/readyz` on 9902 and sends the replica's Nodes to the others with `Reconnect` ([Heartbeat and backpressure](#heartbeat-and-backpressure)); then a leader hands leadership to another voter through Raft's leadership transfer and waits up to 10 s (target) for it, a second SIGTERM or SIGINT skipping the wait, before the listeners close. The requests in flight then have 5 s (target) to end while the Control Store serves on, so the leader's answer to one that this replica forwarded still arrives, and `ruralz-control` exits 0. Raft picks the voter whose replication is furthest along, catches it up and has it campaign, and gives up an attempt after one election timeout. It does not look whether that voter still answers, so the leader names the voter itself once an attempt failed or a voter is away: one that it is in contact with ([Removing a voter](#removing-a-voter)), each in its turn, first the one it heard from last. The attempts follow one another a heartbeat timeout apart until another voter leads or the 10 s pass. A `postgres` leader releases its lease for the replica that it heard from last, and for the next one when that does not take it; one that stops waits 4 s (target) at most, and not at all while no other replica reports to it. `POST /api/v1/replicas/{serverId}/transfer`, or Transfer leadership in Ruralz Console Settings, does the same without stopping the named replica, a no-op unless it leads: `admin`, audited, refused with `RZ-CP-004` when there is no other voter or none took over within the 10 s. Upgrades, rollbacks and voter removal move leadership this way.

### Removing a voter

Replacing a voter after volume or zone loss starts with `DELETE /api/v1/replicas/{serverId}`, or Remove voter in Ruralz Console Settings: `admin` with step-up TOTP, audited. A follower forwards it; only the leader acts, as a Raft `RemoveServer` of that server ID, then revokes the replica's peer certificate so the old volume cannot rejoin. It is refused with `RZ-CP-019` when it names the leader ([transfer leadership](#leadership-transfer) first) or when the voters left in contact with the leader would not form a majority of the new voter set; a voter is in contact when the leader heard from it on a Raft connection within one election timeout. The revocation commits in one entry with the removal's audit entry. An `admin` then mints a join token with `POST /api/v1/replicas`.

Under `postgres` the removal, the revocation and the audit entry commit in one transaction. It is refused with `RZ-CP-019` only when it names the leader, since the replicas that are left need no majority. The removed replica halts as soon as it reads the entry. The requests in flight end there as in any stop, so it still answers its own removal when it forwarded that. No token is needed for the one in its place.

The same call takes a [regional relay](#the-regional-relay) off, Planned (M4: Multi-region), under either driver and without a rule on a majority: one entry removes its record, revokes its server ID and audits `control.replica.removed`. Every replica then refuses it, and its Nodes go to another address. Its 8091 certificate stays valid until it ends, so a Node that dials that address still finds a relay there, which has nothing new to give and no way to the leader.

On Kubernetes the chart's replacement Job makes both calls ([T4](../operations/01-deployment-topologies.md#install-and-replacement-of-replicas)) with an API token an `admin` issues under Access. The token never expires, and its scope admits only four operations: `GET /api/v1/trust`, which the Job reads to keep the pods' pinned fingerprints current; `GET /api/v1/replicas`, which names the server ID of the replica at a waiting pod's address; `DELETE /api/v1/replicas/{serverId}`, for which the scope stands in for step-up TOTP; and `POST /api/v1/replicas`. The Job removes only a replica at a waiting pod's address that no longer reports. A CronJob runs it every minute (target), a no-op unless a `ruralz-control` pod waits on an empty volume. Under `postgres` no pod waits: one on an empty volume serves as a new replica, and the Job removes the one that it replaced, which is silent while another one reports from the same address. Elsewhere an `admin` makes both calls.

In a release of relays, Planned (M4: Multi-region), the Job calls the REST API of the home Region with a token of the same four operations, and replaces relays alone ([A release of relays](../operations/01-deployment-topologies.md#a-release-of-relays)).

### Readiness on port 9902

Per pack 8.5, `/healthz` means the process responds; `/readyz` returns 200 with `{"status":"ready"}` once the Control Store loaded, every port that the replica serves is bound and has its certificate, 8090, 8091 and 8092, and the replica is not draining, never failing on quorum loss or staleness, and otherwise 503 with `{"status":"not_ready","reasons":[…]}`, each reason `control_store_loading`, `halted`, `listeners_unbound`, whose `detail` names a port that still waits for its [certificate](#certificates-and-replica-join) or the end of a [retired](#a-retired-deployment) deployment, or `draining`. A replica waits for certificates only until the leader issued them once: every later start finds them in the data directory. A [regional relay](#the-regional-relay) serves 8091 alone, and its state counts as its Control Store. So no Service leads a client to a port that ends each handshake, and once the first replica of a new deployment is ready, its [bootstrap credential](#bootstrap-credential) is stored. Loaded means the newest readable local snapshot restored and the committed entries after it applied, up to the commit index the replica persisted after its last log write or clean shutdown, so a replica serves its committed state before any leader contact; a replica that halted under the [upgrade rules](../engineering/04-release-versioning-and-compatibility.md#ruralz-control-upgrades) never loads. Under `postgres` loaded means that the replica applied the log as the database held it, and that the deployment took it in, which a new replica has to wait for: no Node and no client reaches one that the others do not know. The [conversion webhook](#conversion-webhook) answers from the start whatever `/readyz` says, but its Service leads to ready replicas alone. `/metrics` and `/debug/*`, whose `/debug/pprof/` serves the Go profiles, require authentication as on 9901 (TB-9). Every path answers `GET` and `HEAD` alone, so none reads a body.

Over Raft a replica reads its Control Store from its own disk before its ports serve. Under `postgres` the ports serve first, so a replica that starts without its database stays up and says what it waits for: the `detail` of `control_store_loading` names what became of the connection, or that no leader has taken the replica in yet. Until the Control Store loaded, 8090 serves Ruralz Console and answers every operation of the REST API `RZ-CP-004`, and 8091 ends every handshake. A reload applies and a stop ends the replica all the same.

Under systemd ([T5](../operations/01-deployment-topologies.md#t5-and-t6-vms-with-systemd-and-edge-sites)) a replica reports the same state to the service manager through `sd_notify(3)`. It sends `READY=1` once its ports serve, whether or not the Control Store loaded, so a start never waits for a quorum or a database, with `STATUS=` naming the readiness, `ready`, `not ready: <reasons>` or `draining`; `STATUS=` follows once the Control Store loaded, once the ports have their certificates, whenever what the replica waits for changed, looked at every 5 s (target), and whenever it fails. A stop that SIGTERM or SIGINT starts sends `STOPPING=1`; a replica that failed sends none, keeps its `STATUS=` and exits 1, and the service manager restarts it. When the unit sets a watchdog, the replica sends `WATCHDOG=1` as soon as its admin server and its Control Store have each answered, then every half interval while each has answered within the interval: `/healthz` on 9902, and a read of the committed state, which waits while the application of an entry hangs. A replica that is loading or lost its quorum answers both.

### Faults

Every goroutine that Ruralz Control starts recovers a panic, by the [rules of a Node](03-data-plane.md#faults), and the replica logs it once, with the stack of the place where it happened. A [regional relay](#the-regional-relay), Planned (M4: Multi-region), does the same. What a panic ends depends on the work:

| Work | What its panic ends |
|---|---|
| A request to 8090, 8091, 8093 or 9902, also one that another replica forwarded | That request: its stream over HTTP/2, or else its connection |
| The Control Stream of a Node | That stream; the Node connects again |
| A connection between two replicas: on 8092, or under `postgres` a stream of [letters](#letters-between-the-replicas) | That connection. A letter whose handling panics is dropped, and a status request is then answered with a failure |
| A connection of a regional relay on 8092, Planned (M4: Multi-region), at the replica | That connection; the relay opens another one |
| A try of a regional relay to be [fed](#relay-feed), Planned (M4: Multi-region), and the feed that comes of it | That try, which has failed: the relay goes on with the state that it has and asks the next replica. After a panic in the middle of a change it takes the whole state |
| The build of a Revision, the fetch of a Git repository, or another step of the Git source | That build, fetch or step, which has failed; the source tries again after its backoff |
| The [CRD source](#crd-sources) of a namespace | That source, which starts again after the backoff of a failed watch |
| What a Rollout finds out beside its passes, such as an answer of the metrics store | That check, which has failed and runs again |
| Content that is read for a Node, or that the [Plugin pull relay](#plugin-pull-relay) fetches | That read or fetch, which has failed |
| An export of telemetry | That export, which has failed |
| Everything else: the Control Store, the work of a leader, and every loop and queue that serves no single request, Node or source | The replica, which stops |
| Everything else on a regional relay, Planned (M4: Multi-region): its reports, its fetches of content, and every loop and queue as on a replica | The relay, which stops |

The replica stops in the order that a [signal](#leadership-transfer) has it stop in: its Nodes go to the other replicas, a leader hands leadership over, the requests in flight end and the listeners close. A relay does so too, with no leadership to hand over, and its Nodes go to the other relays of their Region or to their [second address](#a-second-address). Then the process exits 1, so the process manager starts it again. What a panic left behind may keep other work from ending, so the process waits 5 s (target) at most for the goroutines that are left. A step of the stop that panics keeps no later step from running, and makes the exit code 1. Under `postgres` a leader whose Control Store panicked releases its lease at once.

A panic in the start ends the start: the process closes what it had opened, writes the type and the stack of the panic to standard error and exits 1.

The goroutines that `hashicorp/raft`, pgx and other libraries start are theirs, and a panic there that the library does not recover ends the process without a stop. So does a panic in the state machine over Raft, which applies the entries on a goroutine of its own. Where pgx has Ruralz Control open a connection, a panic is recovered, and the connection has failed to open.

### Backup, restore and `postgres`

`ruralz control backup` writes a snapshot of the state machine plus referenced content, consistent at one index, through `POST /api/v1/backup`; downloads are audited. The leader encrypts every backup to all the PEM public keys `backup.recipientFiles[]` lists in [process configuration](#process-configuration), read again for each backup, so no `admin` token chooses a key and `ruralz control backup` takes no recipient flag. Each recipient file holds a PKIX `PUBLIC KEY`, X25519 or P-256; the matching private key, a PKCS#8 `PRIVATE KEY` as `openssl genpkey` writes it, stays offline. The leader's online key signs both the backup and its revocation list, which a restore verifies through the backup's anchor set against the trust root that signed `--anchor-set`.

A backup file, `ruralz.backup.v1`, holds these parts in order, every length 4 bytes, big-endian:

| Part | Content |
|---|---|
| Magic line | `ruralz.backup.v1` and a line feed |
| Header, in the clear | Its length, at most 1 MiB (target), and the RFC 8785 canonical JSON of `format`, `id` (a ULID), `created`, `index`, `version` (the Control Store's), `binaryVersion`, `storeEpoch`, `serverCaFingerprint`, `anchorSet` (the accepted one, as a `Signed` object), `rootChain`, whose `roots[]`, oldest first, hold each root's `keyId` and `publicKey` and, for a root a link named, that link's version as `since`, and `recipients[]`, each with `keyId`, `kem` (the RFC 9180 identifier, 16 for P-256 and 32 for X25519), `enc` (the encapsulated key) and `sealedKey` |
| Chunks | The Control Store's stream, encrypted under a random 256-bit data key with AES-256-GCM, 64 KiB of it in every chunk but the last. Each chunk is a flag byte, 1 on the last and 0 on the others, its length and the ciphertext with its 16-byte tag |
| Trailer | Its length, at most 64 KiB (target), and the `Signed` backup manifest in JSON, which ends the file |

The data key is sealed to every recipient with HPKE (RFC 9180) in base mode: DHKEM(X25519, HKDF-SHA256) or DHKEM(P-256, HKDF-SHA256), as the recipient's key selects, HKDF-SHA256 and AES-256-GCM, with the info `ruralz backup v1`. A chunk's nonce is its 8-byte big-endian number, counted from 0, three zero bytes and its flag, and its additional data is the SHA-256 of the magic line and header, so a reordered, cut, extended or re-headed stream fails to open. The manifest signs that digest and the plaintext stream's, so whoever holds no private key, as `ruralz control backup` on the file it downloads, still verifies the header, the framing and the signature, and a restore verifies every byte.

The Control Store writes the stream that encryption wraps: a header with the index and Control Store version, the state-machine snapshot in chunks, every content object it references, which stay pinned until the backup holds them, and an end frame with the counts; a backup that misses an object fails with `RZ-CP-015`. Before the first byte the leader checks that a recipient is configured, else `RZ-CP-015`, and that the accepted anchor set lists the online key that signs, else `RZ-CP-014`, then sends the status at once; a failure after it breaks the answer off and is audited, so the client holds no trailer and no backup.

A completed backup is recorded in the Control Store with its `control.backup.created` entry before its trailer is sent, and holds every audit segment sealed at or before its index. The record holds the backup's `id`, `index`, time, `storeEpoch`, header digest, size, recipients and who took it; `GET /api/v1/backup` lists the records newest first, and the leader deletes one older than `audit.retentionDays`. `GET /api/v1/backup/revocation-list` answers the Node revocation list, the `node.id` and unexpired certificate serials of every revoked Node, its download audited under the same action. A list above 1 MiB (target) is refused with `RZ-CP-015`; a restore without one has every Node re-enroll.

`ruralz control restore` runs only from the host CLI into an empty deployment, supplying the operator private key that decrypts the backup, under three rules: a root-signed anchor set with a new online key opens a higher `storeEpoch` before any delivery; sessions and API tokens are invalidated; and without an operator-supplied revocation list, Node certificates issued before the restore are refused until their Nodes re-enroll, so those Nodes serve detached. Nodes it refuses with `RZ-CP-003`, unknown identities included, re-enroll in the background while serving, under a new `node.id`.

A restore always starts in the [restore hold](../operations/04-high-availability-and-disaster-recovery.md#holding-deliveries-during-recovery); a first `serve` on an empty Control Store, as in a rebuild from Git, starts in it only when process configuration sets `bootstrap.restoreHold: true`, and commits the hold in the [bootstrap credential](#bootstrap-credential)'s entry, so nothing can be signed before it. In the hold each Cluster's assignments follow the active digests its Nodes report, and nothing new reaches a Node until an `admin` with step-up TOTP confirms the hold with `POST /api/v1/control-store/confirm`, Confirm in Ruralz Console Settings or `ruralz control confirm`, audited; the answer holds the hold it ended, and a confirmation without a hold changes nothing. `GET /api/v1/control-store` shows since when the hold stands, its reason, `restore` or `rebuild`, and each Cluster with its adopted digest, the one it [continues with](#rollouts-after-a-restore-or-a-rebuild), every active digest its connected Nodes report, how many Nodes run it and whether the deployment holds that Revision, and how many Nodes run none. The deployment withholds `clusterNodeCount` until qualification catches up, so Nodes keep their last count.

A restore runs twice. `ruralz control restore --prepare` verifies the backup with the operator's private key, generates the restored deployment's online key, stores it wrapped under the key-encryption key as `restore-online-key` in the data directory, and prints its public half with two objects for the offline root: an anchor set that lists that key alone, with the backup's server CA fingerprint, Plugin trust policy and `compromisedSince` and without a `storeEpoch`, so signing it opens one; and a retirement record. It refuses a data directory that holds anything, an earlier prepared key included, as the root may have signed that one. Both runs refuse with `RZ-CP-015` a backup whose header names a Control Store version above their binary's, so the operator learns of it before the root signs. The second run verifies the backup again and refuses with `RZ-CP-015` an `--anchor-set` that the newest root of the backup's chain did not sign, opens no `storeEpoch` above the backup's, names another server CA or omits the prepared key; and a `--revocation-list` that no online key of the backup's anchor set signed, of another `storeEpoch`, or taken before the backup's index. It removes `restore-online-key` last, and a failed restore leaves that file alone in the directory.

A data directory that holds `restore-online-key` is an unfinished restore: `ruralz control serve` and `ruralz control join` refuse it, so neither starts another deployment or replica where the restored one goes. A restore that was killed also leaves what it had written, which the next restore refuses until the operator removes everything but that file.

A retirement record names a pre-restore deployment by its `storeEpoch` and 8091 server CA fingerprint. `--prepare` reads both from the backup, the offline root signs the record with the anchor set, and `ruralz control restore --retirement-record PATH` stores it, refusing one another root signed or that names another deployment. The restored deployment sends it to every Node with the anchor set; Nodes refuse the named deployment and present the record in `Hello`. A replica or relay given a record naming its own deployment [is retired](#a-retired-deployment).

In the Control Store a restore refuses, with `RZ-CP-015` and leaving no Control Store behind, a non-empty data directory, a truncated or recounted stream, a backup in a Control Store version above the restoring binary's, a backup missing a referenced object, and an anchor set that opens no epoch above the backup's. It revokes every member, pending member and regional relay of the backup, so the predecessor's replicas reach none of the restored ones, and its relays [join anew](../operations/04-high-availability-and-disaster-recovery.md#a-relay-after-a-restore); empties the records of sessions, API tokens, unredeemed enrollment and join tokens and the bootstrap credential, while accounts, their role bindings, passwords and TOTP enrollments stay; appends the audit fork record `control.restored`; accepts the anchor set, which resets every Cluster's sequences and makes the prepared key active; and writes the result as the newest snapshot with this one voter at term 1, so serving the directory elects it. The key-encryption key must open every key that the backup holds. The replica's peer certificate and its chain come from the restored peer CA, so other replicas join from the first `serve`. The predecessor's assignments, at a lower `storeEpoch`, are never accepted or served there.

`GET /api/v1/control-store` shows the restore: the backup and its index, both `storeEpoch`s, whether a revocation list came with it, and each deployment a stored retirement record names.

The stream is the same whichever driver wrote it, so a backup taken under one restores into the other. That is how a deployment changes its `controlStore.driver`, a backup and a restore like any other, which opens a new `storeEpoch` ([Changing the Control Store driver](../operations/04-high-availability-and-disaster-recovery.md#changing-the-control-store-driver)). The process configuration that `RURALZ_CONFIG` names says into which one `ruralz control restore` writes.

A restore into PostgreSQL, Planned (M4: Multi-region), follows the same rules into an empty data directory and a database without a Control Store. It reads and verifies the whole backup first, and then writes everything in one transaction, so a restore that fails leaves the database as it was. The restored deployment has an ID of its own, so a replica of the one before that reaches its database halts with `database_diverged`. `--prepare` also connects to the database and refuses one that holds a Control Store, so the operator learns of it before the root signs. When the connection breaks at the `COMMIT`, the restore looks for up to 30 s (target) what became of it. If it cannot tell, it fails and names the statement to run before the next try, `DROP SCHEMA IF EXISTS ruralz CASCADE`.

### A retired deployment

A retirement record that the trust root signed and that names a deployment retires it for good: a restored deployment took its place, and the two must not both deliver to a Node. A replica learns of the record from a Node, whose `Hello` presents it, or from its own Control Store.

| Part | On a retired replica |
|---|---|
| 8090 and 8091 | Closed. Every Control Stream ends with `RZ-CP-004`, and the requests in flight have 10 s (target) to end |
| The other replicas | The replica sends the record to the leader, again every 5 s (target) until the Control Store holds it. The leader commits it once, audited as `trust-policy.changed`, and with that every other replica is retired too |
| The data directory | Keeps a record that a Node presented, in `retirement-record.json` and before the leader is sent it, so a replica that stops before a leader committed it, as in a minority or without its database, starts retired and sends it again. A record there that cannot be read refuses the start |
| 8092, 9902 and 8093 | Serve on, but the replica takes no forwarded request and lets no replica join. `/readyz` answers 503 with `listeners_unbound`, whose `detail` names the retirement, and the gauge `ruralz_control_retired_info` is 1 |
| The leader | Once the Control Store holds the record, it polls no Git source, builds no Revision, moves no Rollout and writes no CRD status: the restored deployment does. It takes its [webhook](#conversion-webhook) out of the CRDs, which the restored deployment then names its own in |

A [regional relay](#the-regional-relay), Planned (M4: Multi-region), learns of the record from its feed or from a Node, and passes one of a Node on to the leader. It then closes 8091 as a replica does and keeps the record too, and 9902 tells the same of it. A retired replica goes on feeding relays, so that each of them learns of it.

Nothing undoes a retirement. What is left of the deployment can be removed once nobody needs its Control Store any more.

### Finalizing an upgrade

Finalizing is a REST API action, `POST /api/v1/control-store/finalize`, which Finalize in Ruralz Console Settings and `ruralz control finalize` also call: `admin` with step-up TOTP, audited. The leader commits the version-advance entry ([Ruralz Control upgrades](../engineering/04-release-versioning-and-compatibility.md#ruralz-control-upgrades)) only if every replica and regional relay reports N, the 24-hour soak (target) has passed since the last did, and every replica reported its snapshot past the previous version-advance entry; otherwise `RZ-CP-021`. An optional timed soak finalizes without an operator: when process configuration sets `controlStore.finalizeAfter`, a duration, the leader commits the entry itself, audited, once those conditions have held without a break for that long; unset, no timed soak runs. `GET /api/v1/control-store` shows the Control Store version, each reported binary version and snapshot, the soak start and, with a timed soak, when it finalizes. Under `postgres` the advance, its audit entry and the changes of the [schema](#control-store-in-postgresql) are one transaction.

The refusal names each replica and relay that it waits for. A relay that is gone for good holds the finalize up until an `admin` [removes](#removing-a-voter) it, as a replica does; it takes no snapshot, so its version alone counts.

The conditions read committed state: each status report carries the replica's binary version, applied index and newest snapshot index, and the leader commits a report, with the time, when the binary version changes or the snapshot first reaches the last version-advance entry, so the soak start survives a failover and a break restarts it. The finalize audit entry commits in the version-advance entry. Every replica then takes a snapshot keeping no trailing log entries and reports it; under `postgres` the leader takes the one snapshot of the database, and each replica reports that it is there. The leader rejects with `RZ-CP-021` the report of a binary older than the Control Store version or more than one minor above it, and of a newer one while a member has not reported its snapshot past the last version-advance entry; a replica whose report is rejected halts.

## API summary

The REST API on 8090 is versioned under `/api/v1/` and published as OpenAPI; Ruralz Console, the CLI, CI and provisioning use it. Requests carry a session cookie or API token; errors carry `RZ-CP` or `RZ-CFG` codes. Reads need `viewer`.

Resources are `environments` and `clusters` (read only), `sources` (read only: the tracked branches with the state of their last fetch, how the Environment and Cluster definitions stand and how the [CRDs](#conversion-webhook) do), `promotions`, `revisions` (content, diff, the Bundle resources inside a Revision by kind and name, a `digestPrefix` lookup returning at most 2 matches, push by `editor`), `rollouts`, `nodes`, `enrollment-tokens`, `trust`, `revocations`, `drift`, `audit`, `changes` (a Bundle's files, validation of an edit, write-back), `replicas`, `control-store`, `access`, `backup` and `hooks/git` (HMAC). Write roles match the Ruralz Console Act column; `audit`, `access`, `backup`, `revocations`, `control-store` and `replicas`, its health excepted, also need that role for reads. Operations the sections above add:

| Operation | Effect | Role |
|---|---|---|
| `POST /api/v1/revocations` | Adds one entry to the feed of one `cluster`: an `item` of the [Security and identity](08-security-and-identity.md#revocation-items) types, with `exp` or cut-off, and a `reason` of at most 1,024 bytes (target); the leader signs it at the Cluster's next sequence and sends `RevocationUpdate`; at the Cluster's entry cap, `RZ-CP-022`, audited. A credential that an entry already refuses for as long answers 200 with that entry instead of 201, and an item that refuses for longer takes the entry's place | `security-admin` with step-up; audited as `credential.revoked` |
| `GET /api/v1/revocations` | Each Cluster's sequence, high-water mark with its age, cap use by type and `kid` entries whose key is still served, and a page of the entries in force, by Cluster and newest first; `cluster` and `type` narrow it | `security-admin` |
| `GET /api/v1/revocations/{entryId}` | One entry; its ID is its Cluster and sequence joined by a dot, such as `prod-eu.1799056830001`, and stays the same when the feed is signed anew | `security-admin` |
| `DELETE /api/v1/revocations/{entryId}` | Removes a `kid` entry only; other entries expire or are collected, and naming one is `RZ-CP-025` | `security-admin` with step-up; audited as `credential.revoked` |
| `POST /api/v1/rollouts/{id}/approve` | Releases a revert held by `RZ-CP-006` ([Rolling back in three steps](#rolling-back-in-three-steps)) | `approver` with step-up; audited |
| `POST /api/v1/rollouts/{id}/reject` | Discards a revert that dispatched nothing yet, held or not | `operator`; audited |
| `POST /api/v1/replicas` | Mints a join token ([Certificates and replica join](#certificates-and-replica-join)), for a replica or, with `role` and `clusters`, for a regional relay, Planned (M4: Multi-region); under `postgres` one for a replica is refused with `RZ-CP-007`, which says how a replica starts there | `admin`, the replacement Job's scoped API token or the bootstrap credential; audited |
| `DELETE /api/v1/replicas/{serverId}` | Removes a voter or a regional relay ([Removing a voter](#removing-a-voter)) | `admin` with step-up, or the replacement Job's scoped API token; audited |
| `POST /api/v1/replicas/{serverId}/allow` | Planned (M4: Multi-region). Has a regional relay serve the `clusters` of the request and no others ([The Clusters of a relay](#the-clusters-of-a-relay)), and answers with those of its record after and before. A Cluster that the record lacks and nobody defined, and a server ID that is no relay's, are a 404; none, more than 100 (target) or one named twice is `RZ-CP-025` | `admin`; audited, unless nothing changes |
| `POST /api/v1/replicas/{serverId}/transfer` | Moves leadership off that replica ([Leadership transfer](#leadership-transfer)) | `admin`; audited |
| `GET /api/v1/control-store` | Control Store version, reported binary versions and snapshots, soak start, timed finalize; the restore hold with each Cluster's adopted digest; the [restore](#backup-restore-and-postgres) and the retired deployments | `admin` |
| `GET /api/v1/replicas/health` | The replicas' health without what only an `admin` reads (peer addresses, log indexes, configuration digests): the Control Store version, the voters against the majority a write needs, 1 under `postgres`, the restore hold and, for each replica, its server ID, membership, leadership and binary version, whether its configuration matches the leader's, and whether it is reporting, its newest report at most 15 s old (target); after them each regional relay with its Clusters, and without the comparison of its configuration; `RZ-CP-004` while no replica leads | `viewer` |
| `POST /api/v1/control-store/finalize` | Commits the version-advance entry ([Finalizing an upgrade](#finalizing-an-upgrade)) | `admin` with step-up; audited |
| `POST /api/v1/control-store/confirm` | Confirms the [restore hold](#backup-restore-and-postgres), so deliveries resume | `admin` with step-up; audited |
| `POST /api/v1/backup` | Streams a new backup, its ID in `X-Ruralz-Backup-Id` ([Backup, restore and `postgres`](#backup-restore-and-postgres)) | `admin`; audited |
| `GET /api/v1/backup`, `GET /api/v1/backup/revocation-list` | The recorded backups; the signed Node revocation list | `admin`; the list's download audited |
| `GET /api/v1/trust` | The trust root's chain, the accepted anchor set, the online keys and the next anchor set to sign ([Revision signing and verification](#revision-signing-and-verification)) | `viewer`, the replacement Job's scoped API token or the bootstrap credential |
| `POST /api/v1/trust/rotate` | Creates the next online key and answers its public half | `admin`; audited |
| `POST /api/v1/trust/anchor-sets`, `POST /api/v1/trust/root-links` | Accepts an anchor set or root link the trust root signed, else `RZ-CP-024`, and answers the trust with it | `security-admin` with step-up; audited |
| `POST /api/v1/access/users`, `POST /api/v1/replicas`, `GET /api/v1/trust` with the bootstrap credential | First `admin` and `security-admin`; join tokens; the fingerprints of the trust root and the server CA ([Bootstrap credential](#bootstrap-credential)) | Bootstrap principal; the two writes audited |

The operation registry names every operation `<resource>.<verb>`: the `operation` value of `ruralz_control_api_requests_total`, which counts a request no operation matches as `_unmatched`, and an API token's scope names. Each runs where it is placed: a local operation reads the replica's committed state, and a leader operation, every write and every read of the leader's own state, runs on the leader, so a follower forwards it, within its [limits](#port-limits), over the 8092 `ruralz-forward` class, or as [sealed letters](#letters-between-the-replicas) under `postgres`, with the client address and `Host` it saw and its own [span](10-observability.md#span-model) as the parent, and the leader authenticates the original credential again; a replica that no longer leads answers a forwarded request `RZ-CP-004`.

| Operation | Request | Role | Step-up | Placing |
|---|---|---|---|---|
| `openapi.get` | `GET /api/v1/openapi.yaml` | `viewer` | No | Local |
| `session.create` | `POST /api/v1/session` | None | No | Leader |
| `session.delete` | `DELETE /api/v1/session` | A session | No | Leader |
| `access.get` | `GET /api/v1/access` | `admin` | No | Local |
| `access.users.create`, `access.users.delete` | `POST /api/v1/access/users`, `DELETE /api/v1/access/users/{name}` | `admin`; create also the bootstrap credential | Yes | Leader |
| `access.enroll` | `POST /api/v1/access/enroll` | None: the enrollment token | No | Leader |
| `access.signing-keys.create`, `access.signing-keys.delete` | `POST /api/v1/access/users/{name}/signing-keys`, `DELETE /api/v1/access/users/{name}/signing-keys/{id}` | `admin` | Yes | Leader |
| `access.bindings.create`, `access.bindings.delete` | `POST /api/v1/access/bindings`, `DELETE /api/v1/access/bindings/{id}` | `admin` | Yes | Leader |
| `access.tokens.create`, `access.tokens.delete` | `POST /api/v1/access/tokens`, `DELETE /api/v1/access/tokens/{id}` | `admin` | Yes | Leader |
| `audit.list`, `audit.verify`, `audit.export` | `GET /api/v1/audit`, `/api/v1/audit/verify`, `/api/v1/audit/export` | `auditor` | No | Local |
| `nodes.list`, `nodes.get` | `GET /api/v1/nodes`, `GET /api/v1/nodes/{nodeId}` | `viewer` | No | Leader |
| `nodes.revoke` | `POST /api/v1/nodes/{nodeId}/revoke` | `security-admin` | No | Leader |
| `enrollment-tokens.create` | `POST /api/v1/enrollment-tokens` | `security-admin` | No | Leader |
| `replicas.list`, `replicas.create` | `GET /api/v1/replicas`, `POST /api/v1/replicas` | `admin`; create also the bootstrap credential | No | Leader |
| `replicas.delete` | `DELETE /api/v1/replicas/{serverId}` | `admin` | Yes | Leader |
| `replicas.allow`, Planned (M4: Multi-region) | `POST /api/v1/replicas/{serverId}/allow` | `admin` | No | Leader |
| `replicas.transfer` | `POST /api/v1/replicas/{serverId}/transfer` | `admin` | No | Leader |
| `control-store.get` | `GET /api/v1/control-store` | `admin` | No | Leader |
| `control-store.finalize`, `control-store.confirm` | `POST /api/v1/control-store/finalize`, `/api/v1/control-store/confirm` | `admin` | Yes | Leader |
| `revocations.list`, `revocations.get` | `GET /api/v1/revocations`, `GET /api/v1/revocations/{entryId}` | `security-admin` | No | Leader |
| `revocations.create`, `revocations.delete` | `POST /api/v1/revocations`, `DELETE /api/v1/revocations/{entryId}` | `security-admin` | Yes | Leader |
| `backup.list` | `GET /api/v1/backup` | `admin` | No | Local |
| `backup.create`, `backup.revocation-list` | `POST /api/v1/backup`, `GET /api/v1/backup/revocation-list` | `admin` | No | Leader |
| `environments.list`, `environments.get` | `GET /api/v1/environments`, `/api/v1/environments/{name}` | `viewer` | No | Local |
| `clusters.list`, `clusters.get` | `GET /api/v1/clusters`, `/api/v1/clusters/{name}` | `viewer` | No | Leader |
| `revisions.list`, `revisions.get`, `revisions.content`, `revisions.diff` | `GET /api/v1/revisions`, `/api/v1/revisions/{digest}`, its `/content` and its `/diff` | `viewer` | No | Local |
| `revisions.resources.list`, `revisions.resources.get` | `GET /api/v1/revisions/{digest}/resources`, `/api/v1/revisions/{digest}/resources/{kind}/{name}` | `viewer` | No | Local |
| `promotions.list` | `GET /api/v1/promotions` | `viewer` | No | Local |
| `promotions.get` | `GET /api/v1/promotions/{id}` | `viewer` | No | Leader |
| `promotions.approve` | `POST /api/v1/promotions/{id}/approve` | `approver` | Yes | Leader |
| `promotions.reject` | `POST /api/v1/promotions/{id}/reject` | `approver` | No | Leader |
| `promotions.retry` | `POST /api/v1/promotions/{id}/retry` | `operator` | No | Leader |
| `rollouts.list` | `GET /api/v1/rollouts` | `viewer` | No | Local |
| `rollouts.get` | `GET /api/v1/rollouts/{id}` | `viewer` | No | Leader |
| `rollouts.start` | `POST /api/v1/rollouts` | `operator` | Yes | Leader |
| `rollouts.pause`, `rollouts.resume`, `rollouts.rollback`, `rollouts.reject` | `POST /api/v1/rollouts/{id}/pause`, `/resume`, `/rollback`, `/reject` | `operator` | No | Leader |
| `rollouts.approve` | `POST /api/v1/rollouts/{id}/approve` | `approver` | Yes | Leader |
| `drift.list` | `GET /api/v1/drift` | `viewer` | No | Leader |
| `drift.act` | `POST /api/v1/drift` | `operator` | No | Leader |
| `trust.get` | `GET /api/v1/trust` | `viewer`; also the bootstrap credential, for the two fingerprints alone | No | Leader |
| `trust.rotate` | `POST /api/v1/trust/rotate` | `admin` | No | Leader |
| `trust.anchor-sets.create`, `trust.root-links.create` | `POST /api/v1/trust/anchor-sets`, `POST /api/v1/trust/root-links` | `security-admin` | Yes | Leader |
| `session.get` | `GET /api/v1/session`: who the request acts as, with the grants in effect, an API token's operation scope and the credential's end | Any session or API token | No | Local |
| `replicas.health` | `GET /api/v1/replicas/health` | `viewer` | No | Leader |
| `sources.list` | `GET /api/v1/sources` | `viewer` | No | Leader |
| `hooks.git` | `POST /api/v1/hooks/git` | None: the webhook's HMAC | No | Leader |
| `changes.files`, `changes.file` | `GET /api/v1/changes/files`, `GET /api/v1/changes/file` | `viewer` | No | Leader |
| `changes.validate` | `POST /api/v1/changes/validate` | `viewer`; its online checks `editor` | No | Leader |
| `changes.create` | `POST /api/v1/changes` | `editor` | No | Leader |
| `revisions.push` | `POST /api/v1/revisions` | `editor` | No | Leader |

An operation on an Environment, a Cluster or what belongs to one is scoped: a role bound to that Environment, to that Cluster or globally grants it, an Environment's binding covers its Clusters, and a list answers only what the caller's roles cover. A promotion of definitions is one decision, so reading or deciding it takes the role for every Environment and Cluster it changes, a Cluster that moves in both Environments. Every other operation needs its role globally. Naming an Environment or a Cluster that does not exist is 404 for a role bound globally; every other role gets the `RZ-CP-007` of one it does not cover. A problem document's status follows its code: 400 for `RZ-CP-025`, or 404 when what the request names does not exist and 409 when what it creates exists or has no room; 401 for `RZ-CP-026` and `RZ-CP-018`; 403 for `RZ-CP-007`; 409 when the current state refuses the request (`RZ-CP-005`, `RZ-CP-006`, `RZ-CP-008`, `RZ-CP-009`, `RZ-CP-012`, `RZ-CP-016`, `RZ-CP-017`, `RZ-CP-019`, `RZ-CP-021`, `RZ-CP-022` and `RZ-CP-023`); 422 for refused content, `RZ-CP-024` and `RZ-CFG` codes, with the `diagnostics` of `ruralz bundle validate --format json`; 502 for `RZ-CP-011`; 503 for `RZ-CP-004`, `RZ-CP-010` with `Retry-After`, `RZ-CP-013`, `RZ-CP-014` and `RZ-CP-020`; and 500 otherwise.

A request's body holds at most 1 MiB and arrives within 10 s of the end of the header (target); that of `session.create` and `access.enroll`, which brings the credential itself, at most 16 KiB (target). An upload may be longer and has 2 minutes (target): 96 MiB for `revisions.push`, 8 MiB for `changes.validate` and `changes.create`, and 25 MiB for `hooks.git`, the most GitHub sends (target) ([source](https://docs.github.com/en/webhooks/webhook-events-and-payloads#payload-cap)). A longer body is 413 and a later one 400, both `RZ-CP-025`, and over HTTP/1.1 the connection closes after that answer ([Port limits](#port-limits)). The leader holds at most 192 MiB of bodies with source files at a time, 96 MiB of them for one source address (target), and answers one that does not fit `RZ-CP-010`.

An operation that takes no body never sees one that a request brings all the same, and a refused request leaves its body unread. Over HTTP/1.1 the next request of the connection follows such a body, so the replica reads past it before it answers: up to 256 KiB, for 10 s at most (target). When that does not reach the end, or the client waits to be asked for the body (`Expect: 100-continue`), the connection closes after the answer. That answer is the 413 or 400 above for an operation that takes no body. Over HTTP/2 a body belongs to its stream and is dropped.

Requests authenticate with a session cookie, an API token or the bootstrap credential as a bearer token. Creating an account answers with its enrollment token, `rzenroll1.` followed by the base64url of 32 random bytes, stored as its hash and valid 1 hour (target), and the account's person redeems it once at `POST /api/v1/access/enroll` with a password of their own, receiving the TOTP enrollment URI in that answer only, so an account's creator never knows its credentials; an account that has not enrolled cannot sign in, and one whose token expired is deleted and created again. A session starts at `POST /api/v1/session` with the user, password and a TOTP code: its cookie `ruralz-session`, 32 random bytes stored as a SHA-256 hash, is `HttpOnly`, `Secure` and `SameSite=Strict` and lasts 8 hours (target), and every write the session makes echoes the `ruralz-csrf` cookie, derived from the session, in `X-Ruralz-CSRF`, else `RZ-CP-007`. Ten sign-in failures within 10 minutes (target) for one user or one source address, an IPv6 address by its /64, lock that key for 10 minutes (target), and every refused sign-in reads alike, naming no failed factor; an attempt refused while locked counts `ruralz_control_auth_failures_total`, and the leader audits each minute's failures in one `session.failed` entry. An API token is `rzapi1.<id>.<secret>`, stored as the secret's hash, issued by an `admin` for one user with a subset of that user's bindings that the issuer holds too, so no token carries `approver` for an issuer without it, which shrink with the user's, and optionally an operation scope; it lives 1 to 365 days, 90 by default (target), and only a token scoped to the replacement Job's operations, reading the trust root's and the server CA's fingerprints, listing the replicas, minting a join token and removing a voter, may never expire. A session or token whose user no longer exists admits nothing. An operation that needs step-up takes a fresh TOTP code of the acting user, each code accepted once, in `X-Ruralz-TOTP`; without a valid one the answer is `RZ-CP-007` with `stepUp: true`, and a token scoped to voter removal stands in for that operation's step-up, as the replacement Job's does, while every other step-up holds for tokens too. Errors are problem documents whose `requestId`, the ID of the request's [trace](10-observability.md#propagation), the `X-Request-Id` header also carries; a missing or failed credential is 401 `RZ-CP-026` and an invalid request 400 `RZ-CP-025`, 404 for an unknown resource, 409 for one that exists.

Ports: 8090 REST API, Ruralz Console and webhooks; 8091 Control Stream and [Plugin pull relay](#plugin-pull-relay); 8092 [peer layer](#the-classes-of-8092), with `postgres` for regional relays alone; 8093 [conversion webhook](#conversion-webhook); 9902 admin. This document owns the `RZ-CP` registry (pack 8.6):

| Code | Meaning |
|---|---|
| RZ-CP-001 | Enrollment token rejected, for any reason |
| RZ-CP-002 | `node.id` taken: enrolled already, or on a newer stream |
| RZ-CP-003 | Node identity revoked or expired |
| RZ-CP-004 | No quorum, leader or lease |
| RZ-CP-005 | Promotion gate not satisfied |
| RZ-CP-006 | Awaiting approval |
| RZ-CP-007 | RBAC or separation-of-duties denial, or a refused replica `Join` |
| RZ-CP-008 | Rollout transition not allowed |
| RZ-CP-009 | Another Rollout is active for the Cluster |
| RZ-CP-010 | Shed; retry later |
| RZ-CP-011 | Git fetch or authentication failed |
| RZ-CP-012 | Write-back conflict or push failed |
| RZ-CP-013 | Content quorum write failed |
| RZ-CP-014 | Signing key unavailable |
| RZ-CP-015 | Backup or restore failed |
| RZ-CP-016 | Revision is for another Environment |
| RZ-CP-017 | Revision never `complete` in this Cluster |
| RZ-CP-018 | Webhook signature invalid or rate-limited |
| RZ-CP-019 | Voter removal refused: leader or quorum |
| RZ-CP-020 | Revocation entries unavailable, or the entry cap is reached |
| RZ-CP-021 | Finalize refused, or a status report from a binary newer than the Control Store version allows is rejected |
| RZ-CP-022 | Revocation entry refused: the Cluster's entry cap is reached |
| RZ-CP-023 | Rollback or revert target tombstoned: an older Revision that holds a revoked API key hash |
| RZ-CP-024 | Anchor set or root link refused: its signature, order or content |
| RZ-CP-025 | Invalid REST request: malformed JSON, an unknown field or a bad parameter (400) |
| RZ-CP-026 | REST authentication failed: no, an invalid or an expired credential, or a locked sign-in (401) |

### Port limits

Each port of a replica bounds how many connections it has and how long one of them waits for its client, so that clients who are many or slow leave room for the others. What is long by its nature has no limit on its length: a Control Stream, a backup, an artifact of the [Plugin pull relay](#plugin-pull-relay) or a profile.

| Port | Connections at a time | Reason |
|---|---|---|
| 8090 | 2,000 (target) | The people, pipelines and Git servers of a deployment open far fewer |
| 8091 | 20,000, of which at most 1,000 without a Node's certificate and 256 of one Node (target) | All 10,000 Nodes of a deployment may come to one replica, each with its Control Stream and a connection for a pull (target). Only a Node that enrolls has no certificate. One Node has a connection for its Control Stream and one for each pull, of which it runs as many at a time as half its processors |
| 8092 | 5,000, of which at most 64 without a peer certificate (target) | Room for eight other replicas, twice as many as a deployment of five has, with all the requests that each may forward, and for Raft (target), or for 64 regional relays that come to one replica, each with its feed, 64 requests and 4 objects (target). Only a replica or relay that joins has no certificate |
| 8093 | 512 (target) | The [conversion webhook](#conversion-webhook) has one client, the API server |
| 9902 | 256 (target) | Probes, scrapers and operators, as on [9901](03-data-plane.md#admin-endpoints) |

A connection counts from its accept until it is closed, whoever closes it. One that comes to a full port closes at once, before its TLS handshake; on 8093 it waits until another one closes. Whether a connection has a certificate, and of which Node, is known only after its handshake, so until then it counts against the ceiling of the whole port alone, and then closes when the port has its share of those without a certificate or of that Node. Every certificate of a Node counts for it, a renewed one too, so a stolen one takes no room from other Nodes. `ruralz_control_connections` tells how many connections are open and `ruralz_control_connections_refused_total` how many were closed at a ceiling ([Control plane observability](10-observability.md#control-plane-observability)); the log tells of the first one at each ceiling at once, with its Node, and then once a minute at most how many there were (target). The ceilings come to 27,768 connections together (target). With 1,024 file descriptors for its own files (target) a replica needs 28,792; at start it logs a warning when it may have fewer open, and the systemd unit gives it 65,536 ([T5](../operations/01-deployment-topologies.md#t5-and-t6-vms-with-systemd-and-edge-sites)). With the Control Store [in PostgreSQL](#control-store-in-postgresql) 8092 opens for regional relays alone, Planned (M4: Multi-region), so until then the ceilings come to 22,768 connections there and a replica needs 23,792 file descriptors (target). A regional relay has 8091 and 9902 alone, 20,256 connections, and needs 21,280 (target).

A phase that takes longer than this ends the connection, or over HTTP/2 only the stream when it is a body or an answer:

| Phase | 8090 and 9902 | 8091 | 8092 | 8093 |
|---|---|---|---|---|
| TLS handshake | 10 s (target) | 10 s (target) | 10 s (target) | 10 s (target) |
| Header of a request | 10 s; over HTTP/2 the client's preface has 10 s and its first frame 2 s (target) | As on 8090 | 10 s (target) | 10 s (target) |
| Body of a request | 10 s from the end of the header, 2 minutes for an [upload](#api-summary) (target) | 10 s (target). A Control Stream has 10 s for its `Hello`, and then three [heartbeat intervals](#heartbeat-and-backpressure) without a message (target) | The time it has on 8090, and 10 s of silence (target) | 15 s, with the header (target) |
| Answer | 30 s for each 32 KiB (target) | 30 s for each 32 KiB, 60 s for a message of a Control Stream, and 30 s for a connection that takes no byte (target) | 10 s of silence (target) | 30 s, with the request (target) |
| Silence over HTTP/2 | 25 s without a whole frame, a header being one: a ping after 15 s, and 10 s for its answer (target) | As on 8090 | No HTTP/2 | No HTTP/2 |
| No request | 120 s (target) | 120 s (target) | A connection carries one request and closes; one of Raft stays for its next call | 120 s (target) |

On 8092 silence counts only when Raft does not hear from the other replica either, and a `Join` has 30 s in all (target) ([Replica roles](#replica-roles)). An answer has no limit on its length, so a client that reads slowly gets a whole backup, and one that stopped reading does not hold its connection. 9902 and the files of Ruralz Console take no body: what comes all the same is read past as on the REST API, and over HTTP/1.1 a longer or later one closes the connection without an answer.

Over HTTP/2 a client has at most 250 requests on a connection at a time, and a frame holds at most 16 KiB, since a server sets memory aside for the whole frame once its header is there (target). What nobody has read yet of what a client sent is at most 256 KiB on a connection and 64 KiB for one request, as on [9901](03-data-plane.md#admin-endpoints), and 1 MiB for both on 8090, where the longest upload has to arrive within its 2 minutes over a link with a round trip of a second too (target).

A follower has at most 400 requests with the leader at a time, and 100 uploads beside them (target), so that eight followers find room on 8092, or among the [streams](#letters-between-the-replicas) that pass through a database in its place. The clients of one source address have at most a quarter of each, 100 requests and 25 uploads (target), since a load balancer or a NAT brings many clients under one address. A request past either bound is answered `RZ-CP-010` with `Retry-After`. `Enroll` requests have 64 places of their own on each replica (target), past which a Node gets `RZ-CP-010` too.

A request has its place only while the leader works on it, so the follower reads its body first, within the time and the size of its operation. A replica holds at most 64 MiB of such bodies, 16 MiB for one source address (target), and answers `RZ-CP-010` past that; on the leader these are the bodies of sign-ins and account enrollments, which need no credential. It counts the bytes that arrived, never the length that a header names. An answer of at most 4 KiB is read whole too (target), about as much as `net/http` holds of one anyway, while a longer one streams and keeps the place of its request until the client has it. An upload is too long to hold, so it has its place from its header to its answer, and that is why uploads have places of their own.

What Ruralz Control limits per source address, it counts by IPv4 address, in IPv6 notation too, and by the /64 of an IPv6 address, since a network gives each client one or more of those. A link-local address (`fe80::/10`) counts by itself, as all hosts of a link share one /64 there, and all addresses that cannot be read count as one. Logs and audit entries hold the client's full address.

For each connection of 8090, 8091, 9902 and 8093 the kernel holds, on Linux, at most 128 KiB that the replica wrote and it has not sent, and about 256 KiB that came and nobody has read (target), as on a Node ([Bounded resources](03-data-plane.md#bounded-resources)). 8092 has neither bound: but for a `Join`, only replicas and regional relays get past its handshake, and a follower takes a whole snapshot of the Control Store over it. What a replica has ready for one relay is a message of at most 2 MiB (target), and it makes the next one only once the relay took that.

### Fleet resources

What the REST API answers about Environments, Clusters, Revisions, promotions, Rollouts and Drift. A list holds up to `limit` items, 1 to 1,000 and 100 by default (target), after the `cursor` that the previous page's `next` gives; the last page has no `next`. Environments and Clusters come by name, Drift critical first and everything else newest first.

| Resource | An answer holds | Parameters of the list |
|---|---|---|
| `environments` | The spec in force and the change it came with; the newest Revision; the promoted Revision of each Cluster, in the order a promotion takes them, and `mixed` while they differ; the [conditions](02-configuration-model.md#status-conditions-in-the-crd-path) of the newest change; the promotions that did not end, and the last one when it stopped. One Environment adds its builds, newest first, the newest with its diagnostics | None |
| `clusters` | The spec in force and the change it came with; the Rollout strategy in effect; the promoted and the assigned Revision and, during a Rollout, the one the waiting batches keep; the published Node count, missing while withheld; how many Nodes are connected and what they run; the conditions of its Environment's newest change, `Programmed` as of this Cluster alone; the Rollout under way. One Cluster adds the Revisions a Rollout may return it to. Its history is `GET /api/v1/rollouts?cluster=NAME` | `environment` |
| `revisions` | The source, signing key, size and schema levels; the impact classes of its diff from the Environment's Revision before it and whether that diff grants a Capability; the artifacts it names and who signed them; whether a Cluster uses it and whether it is tombstoned; its conditions. One Revision adds the Environments that recorded it and the content that its resources [pin by digest](02-configuration-model.md#content-pinned-by-digest): each file by its path or image by its reference, with its digest, its size and the resources that pin it | `environment`; `digestPrefix`, 12 hexadecimal digits, which answers at most two Revisions, each once |
| `promotions` | The Revision or the definition changes with the gates they relax; the source with its authors; the state and why; how many approvers it needs, who approved and who asked for a retry. One that awaits approval adds what its Revision changes in each Cluster | `environment`, `state` |
| `rollouts` | The Revision and the one it replaced; the state and why, with whether a pause ends by itself once enough Nodes returned and whether an operator resumed it without them; the plan's size and progress; a revert's approvals. One Rollout adds its batches with their ACKs, gate windows and counters, every gate's result with the external values, what it waits for, what a held revert changes, and the Nodes that refused the Revision, lag, are quarantined or did not answer, at most 1,000 (target), and how many there are | `cluster`, `environment`, `state` |
| `drift` | Each difference with its severity, its Node or replica, what runs and what should, its age and whether the Node is quarantined; also replicas that apply another process configuration than the leader | None |

- Several Environments may record one digest. `environment` says whose record a single Revision means, its newest record by default. `/content` answers the exact `ruralz.canonical.v1` bytes, `/diff` the `ruralz.diff.v1` diff from the Environment's Revision before it, or from the digest in `from` as `fromEnvironment` recorded it, and `/resources` the Bundle resources in canonical form with their conditions, by kind and name, of one `kind` when it is given.
- Approving and rejecting name the `digest` that the user was shown, so nobody decides on a Revision they did not see (`RZ-CP-008`); a promotion of definitions has none.
- `POST /api/v1/rollouts` takes a `cluster` and a `digest`. A revert that `RZ-CP-006` holds is recorded all the same, and the problem document names it in `rollout`.
- `POST /api/v1/drift` takes a `nodeId` and an `action`: `redeliver` sends the assignment again as a `Snapshot`, which ends a quarantine, and `quarantine`, with an optional `reason`, holds the Node back until the Cluster's next assignment or a re-delivery.

## Audit and security

Every state change is audited, including logins, REST API writes, Enrollment, approvals, CRD changes with the field managers the Kubernetes API recorded for them, and key rotations. Entries record actor, role, action, target, digests, source, result and time, and commit in the change's own Raft entry before the write returns. The source of what a regional relay passed on names the relay beside the address; the leader seals them into hash-chained segments of at most 4 MiB (target), once the unsealed entries reach that size or the oldest is an hour old (target). A segment is the RFC 8785 canonical JSON of the previous segment's digest (`prev`, empty for the first), `firstSeq`, `lastSeq` and its `entries`, each with its `seq`, the log's `index` and time it committed at and its `data`, in content format `ruralz.audit.v1`. The Control Store numbers committed entries in order; a seal moves the oldest unsealed entries into a segment object that chains to the previous segment and reaches a content quorum before the seal commits. Audit retention is `audit.retentionDays` in [process configuration](#process-configuration), an integer number of days, 365 by default (target), applied on reload: the leader prunes a sealed segment older than it only once a backup holds that segment, oldest first, at the moment the oldest held segment's newest entry passes the retention or a backup holding it is recorded. Export is OQ-control-plane-and-gitops-12.

[Security and identity](08-security-and-identity.md) owns the full threat model; the sections above mitigate stolen Node certificates, compromised operator or editor accounts, tampered configuration and reconnect storms. Threats specific to Ruralz Control:

| Threat | Mitigation |
|---|---|
| Stolen Enrollment or provisioning token | One use, 1-hour expiry (target), one Cluster, lockout; minting quota, Node cap |
| Stolen online key | Cannot sign anchor sets; emergency removal opens a higher `storeEpoch`, resetting inflated sequences, and refuses to boot Revisions accepted from the key after `compromisedSince` |
| Stolen key-encryption key | Emergency removal as above, then new Node and server CAs, each opening a root-signed epoch |
| Compromised Git account or spoofed commit email | Branch protection; authorship from verified signatures, else two approvers |
| Malicious Bundle author or CRD writer | Registry allowlist; CRD Revisions namespace-bound, gated by promotion and approval, audited |
| Compromised metrics store | Answers external gates only: it can pause a Rollout or fail it into its revert, never pass a batch that Ruralz Control's own gates fail; its server certificate is verified |
| Compromised regional relay | No signing key, no key of a CA; three classes of 8092; what it sees and what the leader takes from it ends at the Clusters of its record; a renewal and the word on revocations need the Node's signature; an `admin` removes it ([Regional relays](08-security-and-identity.md#regional-relays)) |
| Stolen bootstrap credential | Creates only the first `admin` and `security-admin` and join tokens, and reads two public fingerprints; expires within 24 hours (target); audited |
| Stolen token of the chart's replacement Job, which a release of relays, Planned (M4: Multi-region), holds in its own Region | Reads the replicas and two public fingerprints, mints join tokens and removes voters, never the leader or a majority; a replica that joins with such a token lacks the key-encryption key, so it opens no online or CA key; an `admin` deletes the token; joins and removals audited |
| Stolen enrollment token | Enrolls only its one account, once, within 1 hour (target); the account's person then cannot enroll, and an `admin` deletes the account; audited |
| Stolen or altered backup | Encrypted to keys held offline, its CA and online keys wrapped once more under the key-encryption key; signed by the online key, so a restore refuses any change |
| Stale restore | Root-signed epoch; revocation list required |
| Administrator of the `postgres` database, or its stolen credentials | Reads no credential, wrapped key or forwarded request, and speaks for no replica, since [letters](#letters-between-the-replicas) and keys are sealed under the key-encryption key; can change, remove or add records, as the [document on security](08-security-and-identity.md#the-database-of-a-control-store) says |
| `postgres` database that goes back in time, as in a failover that lost commits | Every replica that applied more halts and serves nothing new ([Leadership on PostgreSQL](#leadership-on-postgresql)) |
| Script injected into Ruralz Console, or a page that frames it | The [headers](#serving-ruralz-console) admit only its own files and no frame; answers are rendered as text; the session cookie is `HttpOnly`; step-up for what changes access, voters or trust |
| Compromised Ruralz Control | Limited to what the online key signs; anchor sets need the offline root. As the conversion webhook, it could change objects of the ten kinds while the API server converts them, and no other object of the cluster |
| Many or slow clients of a port | A ceiling on its connections with room for the Nodes and replicas that have a certificate, a time for each phase of a connection, and a share for each source address ([Port limits](#port-limits)) |
| Another client of the conversion webhook | It converts the object that the client sends and nothing else: the webhook reads no object, keeps none and writes none, and its bounds hold for all clients together; a network policy admits the control plane alone where the cluster supports one |

New crossings map to [System overview](01-system-overview.md#trust-boundaries) boundaries: token `Enroll` (TB-5), replica join and the `postgres` database (TB-11), webhooks, registry and Kubernetes clients, the metrics store of external Rollout gates (TB-12), and the relay (TB-13). One has no client credential, the conversion webhook (TB-7), since the API server presents none.

## Open questions

| ID | Question | Options | Owner | Blocking? |
|---|---|---|---|---|
| OQ-control-plane-and-gitops-3 | Configurable batches and gates? | (a) Fixed (current); (b) `Cluster.spec.rollout` fields | configuration-model | No |
| OQ-control-plane-and-gitops-4 | Cluster order? | (a) Lexical (current); (b) a field; (c) parallel | configuration-model | No |
| OQ-control-plane-and-gitops-7 | Forge API integration? | (a) Plain branches (current); (b) GitHub and GitLab adapters | control-plane-and-gitops | No |
| OQ-control-plane-and-gitops-12 | Audit export format? | (a) OpenTelemetry logs; (b) syslog | observability | No |
| OQ-control-plane-and-gitops-18 | Should a revert skip `canary.bake`? | (a) No (current); (b) a field | configuration-model | No |
| OQ-control-plane-and-gitops-21 | Password KDF, and a memory-hard G3 exception? | (a) PBKDF2 (current); (b) argon2id outside FIPS builds | tech-stack-and-libraries | No |
| OQ-control-plane-and-gitops-23 | Node cap and minting quota as fields? | (a) Process configuration (current); (b) `Cluster.spec` fields | configuration-model | No |
