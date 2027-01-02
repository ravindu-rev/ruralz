---
id: ADR-0006
title: "Control Store: embedded hashicorp/raft with raft-boltdb/v2 on bbolt, Postgres optional"
status: accepted
---

# ADR-0006: Control Store: embedded hashicorp/raft with raft-boltdb/v2 on bbolt, Postgres optional

## Context and problem statement

The Control Store holds Ruralz Control's state: Raft-replicated metadata plus digest-addressed Revision content and audit segments on its replicas, all covered by `ruralz control backup` (foundation pack section 2).

The store must elect one leader for the Rollout engine, signer and CAs, apply writes in one order so that [fencing](../architecture/04-control-plane-and-gitops.md#fencing-stale-replicas) holds, survive one or two replica failures and back up consistently at one index. Which consensus and storage stack does this inside one `CGO_ENABLED=0` binary ([ADR-0001](0001-implementation-language-go.md)), without an external service, under Apache-2.0-compatible licenses ([ADR-0002](0002-apache-2-license-no-feature-gating.md))?

## Decision drivers

- **Off the request path**: no request waits on the Control Store (P3), and Nodes serve through quorum loss (P9) ([Vision](../vision/01-vision-and-positioning.md#principles)).
- **Self-contained install**: three `ruralz-control` replicas need no other service, even air-gapped; `postgres` stays an option in the same build (P1).
- **Ordered, fenced writes**: one leader, sequences checked at apply time, only accepted entries delivered.
- **Gates G1 to G3 and S1** ([Selection criteria](../engineering/01-tech-stack-and-libraries.md#selection-criteria)): pure Go, G2 licenses or named MPL-2.0 exceptions, `crypto/tls` peers, a release within 12 months.

## Considered options

1. **Embedded hashicorp/raft with raft-boltdb/v2**: v1.8.0 and v2.4.2 on `go.etcd.io/bbolt`, peers on 8092, and `postgres` optional behind an interface ([source](https://github.com/hashicorp/raft/releases/tag/v1.8.0)) ([source](https://github.com/hashicorp/raft-boltdb/releases/tag/v2.4.2)).
2. **etcd raft**: `go.etcd.io/raft/v3` v3.7.0 with a Ruralz-written transport, log store and snapshot store ([source](https://github.com/etcd-io/raft/blob/main/README.md)).
3. **dragonboat**: `lni/dragonboat` v3.3.8 with its built-in transport and Pebble storage ([source](https://github.com/lni/dragonboat/blob/master/README.md)).
4. **PostgreSQL only**, a required external service; its driver `github.com/jackc/pgx/v5` is MIT-licensed ([source](https://github.com/jackc/pgx/blob/master/LICENSE)).

## Decision outcome

Chosen option: "Embedded hashicorp/raft with raft-boltdb/v2", because, of the researched libraries with a release in the last 12 months (S1), it is the only one that ships consensus, a pure-Go log store, a network transport and a file snapshot store together ([source](https://github.com/hashicorp/raft/blob/main/README.md)) ([source](https://github.com/hashicorp/raft/tree/main)); it released v1.8.0 on 2026-09-16; and it costs four named MPL-2.0 exceptions, not Ruralz-written consensus plumbing. It matches pack section 7 and the [library catalog](../engineering/01-tech-stack-and-libraries.md#library-catalog). Rules:

| Element | Rule | Planned |
|---|---|---|
| Interface | Storage goes only through `internal/controlstore`: `raft` by default, `postgres` optional, with no feature difference (P1), chosen by process configuration (`controlStore.driver`), never a kind or field. `internal/control` works with either through `controlstore.Replica`. Both drivers apply one deterministic state machine, `controlstore.Machine`, so fencing, retention and upgrade rules cannot drift apart, and one suite, `internal/controlstore/controlstoretest`, holds both to the contract. A regional relay has no Control Store: it holds the state that a replica feeds it, which the same services read through the same interface | `postgres` and relays Planned (M4: Multi-region) |
| Consensus | `hashicorp/raft` v1.8.0 or newer, only in `internal/controlstore/raft`. The state machine accepts an assignment or promotion only at the current sequence plus one; replicas serve Nodes only what it accepted, never a committed entry it rejected. Leader services start after `raft.Barrier()` on election, and until it applied every earlier entry the replica refuses writes with `RZ-CP-004`; a proposal `ApplyFuture.Response()` rejects returns the stream's current fence, so the leader re-reads and re-signs at the next sequence | |
| Log and stable store | `raft-boltdb/v2` v2.4.2 or newer, since v2.4.0 and v2.4.1 "should not be used" ([source](https://github.com/hashicorp/raft-boltdb/releases/tag/v2.4.2)), on `go.etcd.io/bbolt` v1.4.1 or newer, with `go-msgpack/v2` encoding. v2.4.2 implements no `CommitTrackingLogStore`, and raft's own `RestoreCommittedLogs` replay sets the applied index before raft scans the log for configuration entries, so a replica whose membership no snapshot holds restarts with none ([source](https://github.com/hashicorp/raft/blob/v1.8.0/api.go)). The store therefore persists the state machine's applied index in the stable store after each log write and at a clean shutdown; at start it loads the newest snapshot and replays the committed entries up to that index itself, then starts raft without a snapshot restore (`NoSnapshotRestoreOnStart`), which scans every configuration entry after the snapshot, and skips the entries raft delivers again by index | |
| Snapshots | `FileSnapshotStore` keeps the two newest state-machine snapshots, never content objects; deleting an unreferenced Revision is a Raft entry, and a backup pins content until it holds every object its index references, so a backup at one index never misses content | |
| Transport | A Ruralz mutual-TLS stream layer on `crypto/tls`, TLS 1.3 only, never the built-in TCP layer ([Control Store transport](../engineering/01-tech-stack-and-libraries.md#control-store-transport)), `internal/controlstore/peernet` for both drivers, owns 8092 and names each connection's class by ALPN, one per connection. A peer certificate names its role and server ID in one URI SAN, `urn:ruralz:replica:<server ID>` or, Planned (M4: Multi-region), `urn:ruralz:relay:<server ID>`, and the role opens the [classes](../architecture/04-control-plane-and-gitops.md#the-classes-of-8092): to a replica `ruralz-raft`, `ruralz-forward`, `ruralz-status` and `ruralz-content`, to a relay `ruralz-feed`, `ruralz-status` and `ruralz-content`, the last one to fetch alone. Only Raft-class connections, so none of a relay, reach `raft.NetworkTransport` via its `Accept`. Only `ruralz-join` takes a token without a client certificate (`VerifyClientCertIfGiven`); Node certificates are rejected (TB-11). A revoked server ID is refused, as is, once the replica knows the membership, one that is neither a member nor pending, and a relay without a record; who is refused loses its open connections too. Under `postgres` 8092 serves relays and their join alone | Relay classes Planned (M4: Multi-region) |
| Content store | Objects stored by digest reach a quorum of voters before the Raft entry referencing them, else `RZ-CP-013`. Followers fetch missing, self-verifying objects from the leader, then the other members, and serve an assignment only once its content is local, also after `InstallSnapshot` or a join. Each replica sends each peer at most 64 MiB/s over 8092 (target), a token bucket holding one second, Raft writes first, so content yields to Raft; entries stay under 1 MiB (target) | |
| Membership | Three voters, or five to survive two failures (target); one voter, tolerating none, only for single-host and development installs; voters SHOULD share one Region. `ruralz control join` redeems a one-time `admin` token in `Join`; the leader signs the peer certificate and records a pending member, a non-voter from its first 8092 connection, its first status report, and a voter once a report's applied index reaches the leader's commit index; replicas report every 5 s (target) ([Certificates and replica join](../architecture/04-control-plane-and-gitops.md#certificates-and-replica-join)). A relay joins with a token of its own, under either driver; its record stands beside the members, and it never counts as one ([The regional relay](../architecture/04-control-plane-and-gitops.md#the-regional-relay)) | Relays Planned (M4: Multi-region) |
| Telemetry | `go-hclog` logs go to `log/slog` ([ADR-0018](0018-telemetry-opentelemetry-prometheus-exporter.md)) through an intercepting logger whose own output is off; a Ruralz go-metrics `MetricSink` forwards Raft's commit time to `ruralz_control_raft_commit_duration_seconds` through an `internal/telemetry` handle and drops raft's other metrics, and the store reads `ruralz_control_leader_info` and `ruralz_control_leader_contact_age_seconds` at collection, so quorum loss and leader churn show in metrics (P10); go-metrics' Prometheus and Circonus sinks are never imported. Under `postgres` the three metrics hold too: the histogram times the transaction that appends entries, and the other two read the lease | |
| Backup | `ruralz control backup` writes a snapshot of the state machine plus referenced content at one index, encrypted with HPKE (RFC 9180, X25519 or P-256, AES-256-GCM) to the operator public keys `backup.recipientFiles[]` names in process configuration and signed by the leader's online key; `ruralz control restore`, given the matching private key, fills an empty deployment at a higher `storeEpoch`. The store writes and reads the stream in the clear, a header, the snapshot in chunks, every referenced object and an end frame with the counts, and fails with `RZ-CP-015`. The stream is the same for both drivers, so a backup of one restores into the other | |
| `postgres` | `github.com/jackc/pgx/v5` with its `pgxpool`, only in `internal/controlstore/postgres`, on PostgreSQL 15 or newer, over TLS with a checked certificate and host name unless the server is on the same machine. Everything is in tables of the schema `ruralz`: the log with a digest over all of it, snapshots, content, the lease, and the letters by which replicas forward status and writes, each sealed under the key-encryption key. A lease row, renewed every 2 s and expiring after 10 s by the clock of the database (target), elects the leader; an append is one transaction that locks the lease, checks its term and the end of the log, and commits with `synchronous_commit` on; the version advance of finalize and the migrations of the schema are one transaction too. A replica whose database went back behind what it applied halts. Changing the driver is a backup and a restore, which opens a new `storeEpoch` ([Control Store in PostgreSQL](../architecture/04-control-plane-and-gitops.md#control-store-in-postgresql)) | Planned (M4: Multi-region) |
| Licenses | `hashicorp/raft`, `raft-boltdb/v2`, `go-immutable-radix` and `golang-lru` are the MPL-2.0 exceptions: unmodified, notices kept, patches to their files published under MPL-2.0 | |

*Figure 1: one replica's storage layers; dashed edges are optional or external.*

```mermaid
flowchart LR
  subgraph rep["Ruralz Control (ruralz-control) replica"]
    lead["Leader services after Barrier: Rollout engine, signer, CAs"]
    srv["REST API 8090 and Control Stream server 8091"]
    iface["internal/controlstore interface"]
    fsm["State machine: accepts sequence equal to current plus one"]
    raft["hashicorp/raft"]
    pgd["postgres driver: lease, log and letters through pgx"]
    logs["raft-boltdb/v2 log and stable store"]
    bolt["bbolt file"]
    snap["FileSnapshotStore"]
    cas["Content store by digest"]
    tls["Peer layer 8092: classes by certificate role"]
  end
  pg["PostgreSQL over TLS, Planned (M4: Multi-region)"]
  peers["Other Ruralz Control replicas and relays"]
  lead --> iface
  srv --> iface
  srv -->|"forwarding classes"| tls
  iface -->|"raft, default"| raft
  iface -.->|"postgres"| pgd
  raft --> fsm
  pgd -.-> fsm
  pgd -.-> pg
  raft --> logs --> bolt
  raft --> snap
  raft -->|"Raft class"| tls
  iface --> cas
  cas -->|"content class"| tls
  tls -.->|"Raft, forwarding, content and relay classes"| peers
```

*Figure 2: one fenced write, from content quorum to acceptance.*

```mermaid
sequenceDiagram
  autonumber
  participant L as Ruralz Control leader
  participant C as Replica content stores
  participant R as Raft log and state machine
  participant S as Replicas serving Control Streams
  participant N as Nodes
  L->>R: Barrier on election, then leader services start
  L->>L: sign assignment at storeEpoch and sequence n plus one
  L->>C: write Revision content, diff and plan by digest
  C-->>L: stored on a quorum, else RZ-CP-013
  L->>R: propose entry carrying the digests
  R->>R: commit on a voter quorum
  R->>R: accept only if the sequence is current plus one
  R-->>L: ApplyFuture response, accepted or rejected
  L->>L: if rejected, re-read and re-sign at the next sequence
  R-->>S: accepted assignment only
  S->>N: Snapshot or Delta once its content is local and verified
```

### Consequences

- Good, because a restarted replica serves its committed state, and is ready, before any leader contact, quorum or not: the store replays the entries its persisted applied index covers. A crash loses at most the entries applied since the last log write, which the leader delivers again.
- Bad, because neither `raft-boltdb/v2` v2.4.2's missing `CommitTrackingLogStore` nor raft's `RestoreCommittedLogs`, which drops the membership a replayed configuration entry holds, gives that recovery, so the replay is Ruralz code ([source](https://github.com/hashicorp/raft/blob/v1.8.0/api.go)).
- Good, because the apply-time sequence check fences a deposed leader: of two signed entries at one sequence only the first in log order is accepted, and no replica delivers the other.
- Good, because high availability is three copies of one static binary, and with the default 1000 ms timeouts failover takes about 1 to 2 s plus election round trips (hypothesis) ([source](https://raw.githubusercontent.com/hashicorp/raft/main/config.go)).
- Bad, because four MPL-2.0 modules bring file-level obligations ([license rules](../engineering/01-tech-stack-and-libraries.md#license-rules)), and raft's exported test harness, a non-test file, links the standard library's `testing` package into `ruralz-control` ([source](https://github.com/hashicorp/raft/blob/v1.8.0/testing.go)).
- Bad, because `raft-boltdb/v2` links the archived `boltdb/bolt` v1.3.1 for `MigrateToV2` ([source](https://github.com/boltdb/bolt)), failing S1; it is on the [watch list](../engineering/01-tech-stack-and-libraries.md#watch-list) with a fork as fallback.
- Bad, because bbolt never shrinks its file after log truncation; only rejoining with an empty store reclaims space.
- Bad, because quorum loss stops writes, logins and Enrollment included, with `RZ-CP-004`, though Nodes keep serving ([System overview](../architecture/01-system-overview.md#trust-boundaries), TB-11; [Sizing and failover](../architecture/04-control-plane-and-gitops.md#sizing-and-failover)).
- Bad, because cross-Region voters slow every commit, since etcd advises election timeouts of ten or more round trips ([source](https://etcd.io/docs/v3.6/tuning/)). Regional Ruralz Control is therefore a read-only relay, Planned (M4: Multi-region), which is no part of the quorum.
- Good, because a relay is fed state and no log entries ([Relay feed](../architecture/04-control-plane-and-gitops.md#relay-feed)), Planned (M4: Multi-region): it is the same under either driver, and a relay gets the records of its Clusters alone.
- Bad, because the 1 MiB entry limit (target) forces a second replication path, the content store.
- Good, because an operator who runs PostgreSQL anyway can leave the quorum to it: under `postgres` one replica that reaches the database is enough to write, and a further one needs no join.
- Bad, because under `postgres` the lease, the log, the snapshots and the letters are Ruralz code, and the database decides what a failover keeps: writes stop while it is away, and a standby without the last commits halts the replicas that applied them ([A Control Store in PostgreSQL](../operations/04-high-availability-and-disaster-recovery.md#a-control-store-in-postgresql)).
- Bad, because both implementations must keep identical fencing, backup and upgrade semantics ([Ruralz Control upgrades](../engineering/04-release-versioning-and-compatibility.md#ruralz-control-upgrades)).

### Confirmation

- **License gate (G2)**, in the PR pipeline's `ci` job: fails on any MPL-2.0 module outside the exception table in each binary's `go list -deps -test=false` ([PR pipeline](../engineering/03-testing-and-quality-strategy.md#pr-pipeline)).
- **Control Store denylist**, same job: `go list -deps ./cmd/ruralzd` contains neither Raft nor pgx (P2). **depguard** keeps `hashicorp/raft` inside `internal/controlstore/raft` and pgx inside `internal/controlstore/postgres` ([Banned imports](../engineering/02-repository-layout-and-conventions.md#banned-imports)).
- **One contract**: the conformance suites of `internal/controlstore/controlstoretest` run on both drivers, for one replica, for three, for a backup of either that the other one restores and, Planned (M4: Multi-region), for what 8092 serves a regional relay.
- **Version floor**: a `require` holds `raft-boltdb/v2` at v2.4.2 or newer; `govulncheck` runs per pull request ([Version floors from advisories](../engineering/01-tech-stack-and-libraries.md#version-floors-from-advisories)).
- **Container-free integration tests**: three replicas over loopback mutual TLS in `internal/controlstore/raft`, with joins, failover, content quorum and fetch, voter removal, leadership transfer, backup then restore, an upgrade finalize, and a replica restarted without a quorum that serves its committed entries from the persisted commit index ([Integration tests](../engineering/03-testing-and-quality-strategy.md#integration-tests)); 8092 MUST refuse Node certificates and certificate-less connections outside `Join`.
- **Real PostgreSQL**: the integration tests of `internal/controlstore/postgres` run on the programs of the machine and in containers of the oldest and the newest supported major version: a failover to a synchronous standby and to one that lagged, a server that crashes, stalls and returns, a connection that breaks at the `COMMIT`, an old dump put back, and no readable credential in any table.
- **Fencing test**: a deposed leader's entry at a taken sequence commits but is never accepted or delivered, also when that leader leads again, and a new leader proposes only after Barrier; a partitioned leader, a follower cut off from a majority, a removed voter's old volume and a restored deployment's predecessor cannot commit and serve no Node with an active digest; under `postgres`, Planned (M4: Multi-region), the transaction of a deposed leader commits nothing.
- **Amendment trigger**: a pull request adding a consensus or storage library, or changing `internal/controlstore`, MUST amend this ADR.

## Pros and cons of the options

### Embedded hashicorp/raft with raft-boltdb/v2

- Good, because `raft-boltdb` is pure Go, unlike the cgo `raft-mdb` ([source](https://github.com/hashicorp/raft/blob/main/README.md)), and `raft-boltdb/v2` declares `go 1.26.0`, below the project floor ([source](https://github.com/hashicorp/raft-boltdb/blob/master/v2/go.mod)).
- Good, because bbolt, go-msgpack/v2, go-hclog, go-metrics and boltdb/bolt are MIT ([source](https://github.com/etcd-io/bbolt/blob/v1.4.1/LICENSE)) ([source](https://github.com/hashicorp/go-msgpack/blob/v2.1.5/LICENSE)) ([source](https://github.com/hashicorp/go-hclog/blob/v1.6.3/LICENSE)) ([source](https://github.com/hashicorp/go-metrics/blob/v0.7.0/LICENSE)) ([source](https://github.com/boltdb/bolt/blob/v1.3.1/LICENSE)).
- Bad, because raft is MPL-2.0 ([source](https://github.com/hashicorp/raft/blob/v1.8.0/LICENSE)), and go-metrics pulls in the MPL-2.0 go-immutable-radix, which pulls in golang-lru ([source](https://github.com/hashicorp/go-metrics/blob/v0.7.0/metrics.go)) ([source](https://github.com/hashicorp/go-immutable-radix/blob/v1.3.1/iradix.go)).

### etcd raft

- Good, because it is Apache-2.0 and more active, and v3.7.0 improved the ReadIndex flow ([source](https://github.com/etcd-io/raft/blob/main/CHANGELOG/CHANGELOG-3.7.md)).
- Bad, because "Users must implement their own transportation layer" and storage ([source](https://github.com/etcd-io/raft/blob/main/README.md)), so Ruralz would own crash-safety-critical storage and transport.

### dragonboat

- Good, because it is Apache-2.0 with built-in transport, snapshotting and log compaction ([source](https://github.com/lni/dragonboat/blob/master/README.md)).
- Bad, because its last release is v3.3.8 of 2023-09-25 ([source](https://github.com/lni/dragonboat/releases)) and master "is our unstable branch for development" toward v4.0 ([source](https://github.com/lni/dragonboat/blob/master/README.md)), so it fails S1.

### PostgreSQL only

- Good, because it needs no MPL-2.0 exception, and a transaction gives the sequence check directly.
- Bad, because every install, single-host and air-gapped included, must run and back up PostgreSQL first.
- Bad, because a lease expiring after 10 s (target) fails over more slowly than Raft's default timing (hypothesis) ([source](https://raw.githubusercontent.com/hashicorp/raft/main/config.go)).

## More information

- Owning document: [Control plane and GitOps](../architecture/04-control-plane-and-gitops.md#control-store-and-high-availability); [foundation pack section 7](../_meta/foundation-pack.md#7-technology-decisions-fixed-details-in-docsengineering01-tech-stack-and-librariesmd-and-adrs) row.
- Related: [ADR-0007](0007-control-stream-protocol.md) (Control Stream) and [ADR-0017](0017-artifact-signing.md) (Revision signing).
- Key custody: by default the online key and CA keys sit in the Control Store, encrypted under a key-encryption key, and the trust-root key stays offline; an optional external signer on Vault Transit or a cloud KMS, which process configuration selects with `signer.driver`, keeps the online key out of the Control Store and its backups, while the CA keys stay in the Control Store ([Revision signing and verification](../architecture/04-control-plane-and-gitops.md#revision-signing-and-verification)).
- Open questions: those above.
- Revisit when hashicorp/raft, at 8 commits in 90 days against etcd raft's 23 ([source](https://github.com/hashicorp/raft)) ([source](https://github.com/etcd-io/raft)), stalls, an advisory names `boltdb/bolt` v1.3.1, or a linked license leaves G2.
