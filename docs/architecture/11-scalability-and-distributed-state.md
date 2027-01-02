# Scalability and Distributed State

## Summary

This document fixes how Ruralz scales out and where shared state lives: per-Node memory, distributed state with numeric accuracy bounds, Cells as blast-radius units, multi-Region rules, per-Node limits and the `RZ-STS` registry. Read it before sizing a Cluster, a State Store or a second Region.

## Scope and non-goals

In scope: the stateless Ruralz Gateway contract; scaling and high availability of Ruralz Gateway, Ruralz Control and the State Store; shared state and its accuracy bounds ([pack 8.8](../_meta/foundation-pack.md#88-rate-limiting-adr-0008), [pack 8.7](../_meta/foundation-pack.md#87-state-store-round-trips)); the post-commit queue [Data plane](03-data-plane.md#goroutines) defers here; the `RZ-STS` registry; Cells, Regions and limits.

Non-goals: Rate Limit, Quota and Response Cache semantics ([Traffic management and resilience](09-traffic-management-and-resilience.md)); Token Budget and Semantic Cache semantics ([AI/LLM gateway](06-ai-llm-gateway.md)); Control Stream and Control Store internals ([Control plane and GitOps](04-control-plane-and-gitops.md)); runbooks ([High availability and disaster recovery](../operations/04-high-availability-and-disaster-recovery.md)); fields ([Configuration model](02-configuration-model.md)).

## Guarantees and principles

Guarantees derive from `P1` to `P10` ([Vision and positioning](../vision/01-vision-and-positioning.md#principles)).

| ID | Guarantee | Principle |
|---|---|---|
| SG-1 | No request waits on another Node, Ruralz Control or the Control Store | P3 |
| SG-2 | Before commit, each Policy makes at most one blocking State Store round trip, within its `stateStoreTimeout` and the per-request deadline | P3, pack 8.7 |
| SG-3 | Losing a Node loses only its in-flight requests, connections and the state [Stateless data plane](#stateless-data-plane) lists, with the effects stated there | P4 |
| SG-4 | A State Store outage costs a request at most one deadline, nothing once the breaker opens, and degrades only its Cell | P9, pack 8.13 |
| SG-5 | A Ruralz Control outage never changes what a Node serves; restarted Nodes boot Last-Known-Good | P2, P9 |
| SG-6 | No request crosses a Region to reach a State Store | pack 8.13 |
| SG-7 | Every per-Node structure has a ceiling, and every accuracy bound is a tagged number | P10 |
| SG-8 | Every degraded state, such as fail-open decisions or dropped writes, is a metric | P10 |

Non-guarantees: limits are exact only inside one Cell; long-lived connections never migrate between Nodes; Ruralz never replicates State Store data between Cells; Nodes never gossip, their only Cluster-wide input being the published Node count (P4).

## Stateless data plane

A Node persists only its enrollment identity, Last-Known-Good, disposable caches and, in Control mode, its signed revocation list and the last published Node count, used flagged stale after a restart, under `${RURALZ_DATA_DIR}` (pack 8.11). This table inventories all in-memory per-Node state.

| Per-Node state | Bound | Rebuilt from | Why losing it is safe |
|---|---|---|---|
| Active snapshot | (K + 2) times snapshot size at peak (hypothesis) | Last-Known-Good, Control Stream, Bundle or OCI pull | Equal digests behave equally |
| Retired snapshots and pins | K = 2 (target) | Nothing | They serve only in-flight requests |
| Resolved `secretRef` values, hashed-key index | One copy per reference | Secret providers | `/readyz` fails until all resolve |
| Local token buckets, over-limit cache, local-only entries | 1,048,576 entries, about 64 MiB (target) | Refilled full; denials relearned | GCRA holds Cell-wide state; at most one extra ceiling per key (target) |
| First-seen budget, Plugin key-rate and Semantic Cache concurrency counters | One counter each; one per shard for Semantic Cache lookups | Reset at start | Warm-up restarts; each limit still applies |
| Published Node count | One integer | Persisted count, flagged stale, then the next `HeartbeatReply`; withheld after a restore or rebuild until qualification catches up, so Nodes keep their last count | Without either, derived ceilings use the full limit, fail-open clamp max(1, `requests` / 100) (target), reason `node_count_unknown` |
| State client connections, per-shard breakers, script SHAs | The [State client](#state-client-and-rz-sts-error-codes) bounds (target) | Redial and `SCRIPT LOAD` | Breakers restart closed; failing calls reopen them within 5 s (target) |
| Per-shard `INFO memory` readings and store byte budgets | One each per shard | First read after start | Stores skip until then (target): no unmetered bytes |
| AI candidate latency averages, cooldowns, breakers | Per `AIModel` candidate | Live traffic, 5% exploration (hypothesis) | About one failed attempt per cooldown per Node (hypothesis) |
| Endpoint sets, health, ejections, breakers, retry budgets, connection pools | Per Upstream; `circuitBreaker.maxConnections` | Discovery, traffic, checks, new dials | A black-holed Endpoint is re-ejected in about `healthCheck.stallTimeout`; dial within `connectTimeout`, TLS within `tls.handshakeTimeout`; 1 s, 1 s and 2 s by default (target) |
| Plugin instance pools, compiled code | Gateway `limits.maxPluginMemoryBytes`; code 512 MiB, [in memory only](05-wasm-plugin-system.md#default-limits) (target) | OCI artifact by digest | Recompiling costs only warm-up |
| Shared data of proxy-wasm filters | 10,000 keys and 4 MiB for each Plugin and artifact digest (target) | Nothing | It is what a filter keeps for itself on one Node, which starts empty ([Instances and requests](05-wasm-plugin-system.md#instances-and-requests)) |
| JWKS keys, upstream OAuth2 tokens | Per issuer or Policy | `jwksUrl`, `tokenUrl` | A Node that cannot refetch fails closed alone (P9) |
| Response Cache hot-entry layer, miss coalescing, revalidation queue and partition holds, `Vary`-name LRU | 64 MiB; 4,096 keys, 256 entries, 4,096 held partitions, 65,536 URIs (target) | State Store; relearned on misses | Extra origin fetches and misses only; a lost hold costs one more lease call |
| Quota denial cache | 65,536 entries, CLOCK eviction, 60 s each (target) | Next Quota script | An evicted or lost denial costs one more script, which re-reads the counter |
| Post-commit write queue | 65,600 items, 101 MiB (target) | Nothing | Dropped-write bounds apply; never an under-charge |
| Span and access-log queues, `/tap` buffers | 8,192 spans; 8,192 records and 4 MiB; fixed `/tap` capacity (target) | Nothing | Drops are counted; metrics restart as counter resets; taps end |
| Streaming output-token counts | One per stream | Nothing | A crash skips settlement, leaving R charged |
| Client connections and streams | 20,000 per Node (target) | Client reconnects | Drain sends GOAWAY and close 1001 first |
| Control Stream session | One stream | `Hello` with the active digest | Ruralz Control answers with nothing, a delta or a snapshot |
| Signed revocation list | One list, at most 100,000 entries per Cluster (target): 32 MiB in Control mode, 16 MiB in file mode (target) | In Control mode the copy persisted under `${RURALZ_DATA_DIR}`, then the Control Stream; in file mode the watched entry file | A restart reloads the list, so a detached Node keeps its revocations |
| `auth.basic` success cache and username buckets | 10,000 and 100,000 entries (target) | Re-verification at the hash rate | No credential skips the hash; a 25 to 50 s ramp (hypothesis) refuses some callers with RZ-AUTH-007 |
| Trace-sampling token buckets | Two per Node (target) | Refilled at start | At worst one burst of extra sampled traces |
| Automatic persisted query cache | 32 MiB (target) | Clients re-register | Clients retry with the full document |
| Event-ingress fetch buffers, uncommitted offsets, unacked messages | Share of `maxBufferedBytes` | Broker redelivery | At-least-once: an Upstream may see a message twice |

So a Node can be killed at any instant: the worst outcomes are an over-charged Quota or Token Budget, a few extra admissions per key, a re-verification ramp for `auth.basic` and redelivered ingress messages.

## Horizontal scaling

### Scale unit

The Node is the scale unit: a Cluster adds Nodes without peer coordination (P4) until its [Cell](#cells-and-blast-radius) ceiling saturates, then a new Cluster forms another Cell. Run one `ruralzd` per network namespace with a CPU and a memory limit on its container: Go 1.25 reads the first for `GOMAXPROCS` ([source](https://go.dev/doc/go1.25)), and `ruralzd` gives the Go runtime 90% of the second (target) as its memory limit where `GOMEMLIMIT` is unset ([Capacity planning](../operations/03-capacity-planning.md#formulas)).

### SO_REUSEPORT and listeners

Ruralz uses `SO_REUSEPORT` only for the Zero-Downtime Upgrade of [ADR-0015](../adr/0015-zero-downtime-upgrades-so-reuseport.md): a new `ruralzd` binds the same ports and the old process Drains. All binders need the same effective user ID ([source](https://man7.org/linux/man-pages/man7/socket.7.html)), and `SO_ATTACH_REUSEPORT_CBPF` steering empties the closing accept queue. It is no scaling mechanism: two production Nodes per network namespace are Not planned; a bigger host scales one Node vertically. Only the test kit's [process harness](../engineering/03-testing-and-quality-strategy.md#process-harness) runs several Nodes on one loopback host, each on its own ports from its own test render.

### L4 load balancing

Nodes sit behind an L4 load balancer, DNS or anycast, which keeps TLS, ALPN and client certificates intact for Ruralz Gateway to terminate.

| Rule | Reason |
|---|---|
| Health-check `/readyz` on 9901 | It fails during Drain, never for a lost Control Stream or State Store (pack 8.5) |
| UDP 8443 for `http3: true` needs a UDP balancer that keeps sending the packets of one client address and port to one Node | The Node that holds a QUIC connection alone knows it. QUIC connections are lost on upgrade (OQ-system-overview-18), and one whose client moves to another address is lost unless the balancer sends it to the same Node |
| No stickiness | Any Node serves any request |
| Balancer idle timeout above the Node's 120 s (target) | The Node closes idle connections first |
| For an `mqtt` or `mqtts` listener, Planned (M4: Event ingress), a balancer idle timeout above its `mqtt.maxKeepAlive`, 30 minutes by default, or a `maxKeepAlive` below that timeout | A device sends nothing for as long as its keep alive, and one that the balancer forgot learns of it only with its next packet |

Long-lived multiplexed connections pin load to their accepting Node; a maximum connection age is OQ-scalability-and-distributed-state-6.

*Figure 1: one Cluster behind an L4 load balancer; dashed edges are off the request path.*

```mermaid
flowchart LR
    clients["API clients and AI agents"]
    dns["DNS or anycast"]
    l4["L4 load balancer: TCP 8080 and 8443, UDP 8443"]
    subgraph cell["Cell: one Cluster and its State Store in one Region"]
        subgraph h1["Host or pod 1"]
            n1["Node 1: ruralzd"]
        end
        subgraph h2["Host or pod 2, Zero-Downtime Upgrade in progress"]
            n2o["Node 2, old process: Draining"]
            n2n["Node 2, new process: SO_REUSEPORT on the same ports"]
        end
        n3["Node N: ruralzd"]
        ss["State Store shards"]
    end
    up["Upstreams"]
    ctl["Ruralz Control"]
    auto["Autoscaler"]
    clients --> dns --> l4
    l4 -->|"new connections, readyz on 9901"| n1
    l4 --> n2n
    l4 -.->|"existing connections finish"| n2o
    l4 --> n3
    n1 --> ss
    n2n --> ss
    n3 --> ss
    n1 --> up
    n2n --> up
    n3 --> up
    n1 -.->|"Control Stream, Node dials 8091"| ctl
    n3 -.->|"Control Stream"| ctl
    auto -.->|"reads CPU, in-flight units, connections"| n3
    auto -.->|"adds or removes Nodes"| l4
```

### Autoscaling signals

Scale out on the first signal over its threshold; scale in only when all are under half of it. Autoscaler minimums MUST hold the pre-provisioned and headroom Node count (target) of [Home Region loss](#topologies) and [Ruralz Control availability](#ruralz-control-availability).

| Signal | Metric | Scale-out threshold |
|---|---|---|
| CPU | Container CPU utilization | 80% × (Z − 1) / Z over 2 minutes for Z zones: 40% at two, 53% at three, 60% at four (target) |
| In-flight units | `ruralz_http_active_requests` (requests only) against 20,000 | 50% of the ceiling (target) |
| Client connections | `ruralz_listener_open_connections` against 20,000, a connection of `protocol="http3"` counted 40 times for the slots it takes ([Bounded resources](03-data-plane.md#bounded-resources)) | 50% of the ceiling (target) |
| Buffered bytes | `ruralz_node_buffered_bytes` against `limits.maxBufferedBytes` | 50% of the budget (target) |
| Gateway-added latency | `ruralz_http_gateway_duration_seconds` p99 | Over 1 ms, the threshold of [SLO-GW-2](10-observability.md#slo-definitions), for 5 minutes (target) |

State Store saturation is a Cell sizing signal: more Nodes add State Store load.

### Warm-up

A new Node is ready (pack 8.5) with cold state: its rate-limit key table warms at the [first-seen budget](09-traffic-management-and-resilience.md#decision-path), and Upstream pools dial on demand, so balancers SHOULD slow-start new Nodes over 30 to 60 s (target).

Scale-out also moves the Node count, which [Control plane and GitOps](04-control-plane-and-gitops.md#replica-roles) raises at most 10% per minute after a 10-minute qualification (target), so derived ceilings lag ([bounds](#consistency-and-accuracy-bounds)), and autoscaled Control-mode Clusters SHOULD declare per-Node ceilings (`limits[].perNodeCeiling`). A declared ceiling c fails open at N_serving × c, so c SHOULD be at most `requests` / N_max, the largest autoscaled Node count (target).

Scale-in is a Drain: `/readyz` fails, GOAWAY goes out and WebSockets close with 1001 ([source](https://www.iana.org/assignments/websocket/websocket.xhtml)), jittered across the drain window. Kubernetes' `terminationGracePeriodSeconds`, 30 s by default ([source](https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/)), MUST exceed the preStop wait plus the exit bound ([Drain deadline plus flush](../operations/02-zero-downtime-upgrades-and-hot-reload.md#drain-timeline-defaults)) (target).

### Scaling Ruralz Control and the State Store

Ruralz Control scales by replicas of about 5,000 [Control Streams](04-control-plane-and-gitops.md#heartbeat-and-backpressure) each, up to 10,000 Nodes (target); deployments SHOULD run at least ceil(N / 5,000) + 1 replicas across zones (hypothesis), so losing one never exceeds stream capacity, with three or five voters. A [regional relay](04-control-plane-and-gitops.md#the-regional-relay), Planned (M4: Multi-region), takes the streams of its Region off the replicas, about as many as a replica holds (hypothesis), and votes for nothing.

The State Store scales by shards. Hash tags keep a partition in one slot, so consumptive calls with equal tags share one script (pack 8.7); a [hot key](#distributed-rate-limits) cannot be split.

## High availability

### Ruralz Gateway availability

A Cluster SHOULD run at least three Nodes in at least two zones (target), sized so that losing the largest zone keeps survivors under 80% CPU (target), which the zone-derived threshold of [Autoscaling signals](#autoscaling-signals) enforces for equal zones. `/readyz` checks and client retries handle Node failure.

### Ruralz Control availability

During a Ruralz Control outage or quorum loss ([Control plane and GitOps](04-control-plane-and-gitops.md#behavior-during-a-ruralz-control-outage)), running Nodes keep their active Revision and stay ready (reason `detached`); restarted Nodes wait up to 5 s for the Control Stream (target), then boot Last-Known-Good; Rollouts and Enrollment are held; the published Node count freezes.

A Ruralz Control restart, failover or lost replica must not collapse the count: after a reconnect storm every stream is under 10 minutes old (target), and a near-zero count sends derived ceilings to the full limit, multiplying hot-key GCRA calls. Only qualified Nodes, keyed by `node.id` in committed state, missing three heartbeats (target) may lower it, and only once the replica holding their aggregates has been up and fresh for a 5-minute reconnect grace (target), the time every Node takes to reconnect after all replicas restart (target); a replica loss or leader failover restarts the grace, and the loss of a regional relay, Planned (M4: Multi-region), restarts it for the Clusters of that relay.

A Cluster without a published count, as at first and after a restore or a rebuild, gets one once the reconnect grace passed and 90% of its connected, ready Nodes that ACKed a Revision qualified (target). Until then the count is withheld, and Nodes keep the last one they know. A qualification outlives streams, replicas and leaders, but none recorded before a restore counts after it. A published count rises at most once per minute, by 10% compounded from where the rise began (target); a new leader starts the rise over from the committed count. A count never drops to zero, which a Node would take for its Cluster's size: it is withheld instead.

New Nodes without Last-Known-Good stay not ready until they enroll (pack 8.11), so autoscaling adds nothing during a long outage; Clusters SHOULD keep 30% headroom above peak (target) (OQ-scalability-and-distributed-state-7).

The Control Store is embedded `hashicorp/raft` with `raft-boltdb/v2` on bbolt ([ADR-0006](../adr/0006-control-store-raft-boltdb.md)), with three voters, or five to survive two failures (target), as etcd advises ([source](https://etcd.io/docs/v3.6/faq/)). With default timeouts of 1000 ms ([source](https://raw.githubusercontent.com/hashicorp/raft/main/config.go)), leader failover takes about 1 to 2 s plus election round trips (hypothesis). With the `postgres` driver, Planned (M4: Multi-region), a replica leads by a lease in the database, and another one takes over 8 to 10 s after the leader was lost (target) ([Leadership on PostgreSQL](04-control-plane-and-gitops.md#leadership-on-postgresql)).

*Figure 2: one Ruralz Control replica's Raft and fencing states.*

```mermaid
stateDiagram-v2
    [*] --> Replica: replica starts, or joins with ruralz control join
    state Replica {
        state "Follower: serves Control Streams from committed assignments" as Follower
        state "Candidate: requests votes on 8092" as Candidate
        state "Leader: Rollout engine, signer, Enrollment, Git watcher" as Leader
        [*] --> Follower
        Follower --> Candidate: no leader heartbeat within HeartbeatTimeout
        Candidate --> Leader: votes from a majority of voters
        Candidate --> Candidate: split vote or no majority, new election after ElectionTimeout
        Candidate --> Follower: a leader with an equal or higher term appears
        Leader --> Follower: higher term seen, or LeaderLeaseTimeout without majority contact
        --
        state "Fresh: leader contact, or is the Leader" as Fresh
        state "Stale, as Follower or Candidate: last assignment only to Nodes without an active digest, nothing to others" as Stale
        state "Rebalancing: sends Reconnect rebalance to its Nodes" as Rebalancing
        [*] --> Fresh
        Fresh --> Stale: no leader contact for one election timeout
        Stale --> Fresh: leader contact restored, or elected Leader
        Stale --> Rebalancing: stale for 30 s (target)
        Rebalancing --> Fresh: leader contact restored
    }
```

[Fencing](04-control-plane-and-gitops.md#fencing-stale-replicas) also runs beside Candidate, so a voter campaigning in a minority partition still rebalances its Nodes after 30 s (target). Without a voter majority, writes, logins and Enrollment stop (`RZ-CP-004`). Voters SHOULD share one Region, since etcd advises election timeouts of at least ten round trips ([source](https://etcd.io/docs/v3.6/tuning/)).

### State Store availability

The State Store is the only shared request-path dependency:

| Rule | Level | Reason |
|---|---|---|
| A primary with a replica and automatic failover across zones | SHOULD | A lone primary's restart fails every Rate Limit open and `closed` Token Budget shut |
| `maxmemory-policy noeviction` where limit, Quota or Token Budget keys live | MUST | Eviction silently resets counters; Nodes raise `state_store_eviction_policy` |
| Persistence where Quota or Token Budget windows exceed one day | SHOULD | A restart otherwise resets long windows (OQ-scalability-and-distributed-state-13) |
| TLS and authentication outside loopback (TB-4) | MUST | Cache entries may hold personal data |
| `SCRIPT LOAD` at connect, reconnect and failover | MUST (Node) | `NOSCRIPT` applies `failureMode`; no second round trip |
| No Active-Active or cross-Region replication of limit keys | MUST NOT | Redis Active-Active replicates non-counter strings last-write-wins ([source](https://redis.io/docs/latest/operate/rs/databases/active-active/develop/data-types/strings/)), and a GCRA TAT is not a counter |

A failover loses the newest TATs and reservations to replication lag, and the Cell applies `failureMode` for about 15 s (hypothesis) ([failure matrix](09-traffic-management-and-resilience.md#failure-matrix)), and [reconnect pacing](#state-client-and-rz-sts-error-codes) keeps redials from stretching it. `redis` topologies are `standalone`, an endpoint that follows the primary; `cluster`; and `sentinel`, which follows the primary its sentinels name ([State client](#state-client-and-rz-sts-error-codes)); failover reporting is OQ-scalability-and-distributed-state-12.

## Distributed state catalog

"Cell" consistency means one State Store deployment in one Region; nothing is consistent across Cells.

| State | Store | Consistency | Algorithm | Failure mode |
|---|---|---|---|---|
| Rate Limit TATs (`ratelimit`), `rz:rl:` | State Store | Atomic per key; Cell-wide; failover may lose recent writes | Local bucket at the per-Node ceiling, then GCRA in one Lua `EVAL` with server `TIME` ([ADR-0008](../adr/0008-rate-limiting-local-bucket-and-gcra.md)) | `open` (default): local buckets only; `closed`: `RZ-STS` |
| Local buckets, over-limit cache | Node memory | Node-local | Token bucket per key; CLOCK eviction in 256 shards (target) | Lost on restart; bounded by GCRA |
| Quota counters (`quota`), `rz:qt:` | State Store | Atomic reserve per key and aligned window or calendar month | Script reserves `config.cost` units; `onLog` refunds them | `open` (default): unmetered; `closed`: 503; dropped refund over-charges |
| Token Budget counters (`ai.token-budget`), `rz:qt:` for a Consumer quota, `rz:tb:` for `config.limits`; a [record](06-ai-llm-gateway.md#shared-and-currency-budgets) of each reservation not settled yet, `rz:tr:` | State Store | Atomic per key and window, in tokens or millionths of a currency unit; budgets on one hash tag reserve all or nothing, others in chain order up to the first that denies; a reservation settles at most once | Reserve R if covered; settle provider usage, or its cost, at `onLog` ([ADR-0014](../adr/0014-ai-api-surface.md), [Shared and currency budgets](06-ai-llm-gateway.md#shared-and-currency-budgets)) | `closed` (default): 503; dropped settlement leaves R charged |
| Response Cache (`cache`), `rz:rc:` | `stateStore.cache` when set, else the State Store; [layout](#response-cache-layout) | Eventual; an entry is valid only while its URI's generation key holds the token it was written under | RFC 9111, fill lease, generation token bump on unsafe methods | `open` (default): bypass; dropped bump: stale up to 25 h (target) |
| Semantic Cache (`ai.semantic-cache`), `rz:sc:` | `stateStore.cache` when set, else the State Store; dedicated connections (pack 7); [layout](#semantic-cache-layout) | Eventual; the nearest neighbor within one partition, by an approximate search on Vector Sets and an exact one on valkey-search and the `memory` driver | Embedding plus similarity threshold ([AI/LLM gateway](06-ai-llm-gateway.md#semantic-cache)) | `open` (default): bypass; no vector commands: `RZ-STS-005` under `closed` |
| Plugin state, `rzplg:<Environment name>:` | State Store via Host Functions | Atomic per key; Plugin-defined | One blocking call per Plugin Policy; one `onLog` write | The Plugin Policy's `failureMode` |
| Published Node count | Control Store, via `HeartbeatReply` | Lagging: 10-minute qualification, rises at most 10% per minute (target); never lowered by Ruralz Control restarts, failovers or lost streams, nor within a 5-minute reconnect grace (target) | Qualified Nodes, keyed by `node.id` | Frozen during a Ruralz Control outage; persisted by each Node and used flagged stale after its restart (pack 8.11) |
| Assignments, Rollout plans, promoted digests | Control Store | Linearizable writes; followers fenced by `storeEpoch` and sequences | The log of the Control Store ([ADR-0006](../adr/0006-control-store-raft-boltdb.md)) | The loss of the quorum, or of the database, stops writes; Nodes keep serving |
| Revision content, audit segments | Control Store content store | Digest-addressed; on a quorum, or in the database, first | Content addressing | Fetched from a peer, or from the database; mismatch is `RZ-CFG-027` |
| Last-Known-Good | Node disk | Per Node; promoted at the promoted digest | Level-triggered promotion (pack 8.2) | Missing in Control mode: not ready |

### Distributed rate limits

A Rate Limit pairs a local token bucket per Node with GCRA in the State Store ([ADR-0008](../adr/0008-rate-limiting-local-bucket-and-gcra.md)). The local bucket denies a pinned client without a round trip, shields the State Store from hot keys, and is the only limiter left while the State Store fails.

*Figure 3: local token bucket, then GCRA in the State Store.*

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant N as Ruralz Gateway Node
    participant B as Local token bucket
    participant SS as State Store shard
    C->>N: request headers
    N->>N: authentication, then the ratelimit Policy evaluates config.key, config.cost and limits[].when
    alt key in the over-limit cache
        N-->>C: 429 RZ-RL-002 with Retry-After, no State Store call
    else key not cached
        N->>B: take cost tokens from each applied limits entry's bucket at the per-Node ceiling
        alt a local bucket lacks cost tokens
            B-->>N: deny
            N-->>C: 429 RZ-RL-001, no State Store call
        else every bucket had them
            B-->>N: admit locally
            alt localOnly Policy, or a first-seen key past the budget on its local-only entry
                N->>N: admit, no State Store call
            else State client breaker open for the shard
                N->>N: apply failureMode without a call
            else breaker closed
                N->>SS: EVALSHA GCRA for every applied limit, cost intervals, server TIME, within the deadline
                alt allow
                    SS-->>N: allow, TATs advanced
                    N->>N: continue the Filter Chain
                else deny
                    SS-->>N: deny with retry-after
                    N->>N: cache the deny until retry-after
                    N-->>C: 429 RZ-RL-002
                else error, NOSCRIPT or deadline
                    SS-->>N: no usable reply
                    N->>N: open admits within local buckets, closed returns 503 RZ-STS
                end
            end
        end
    end
```

**Per-request GCRA.** GCRA runs per admitted request, as pack 8.8 fixes, keeping the Cell limit exact for every key with a GCRA answer while the State Store is healthy, except in the two cases pack 8.8 admits on local buckets alone: a `config.localOnly` Policy's keys, and a first-seen key past the budget B during its 10 s (target) local-only entry, each with its own [bound](#consistency-and-accuracy-bounds). First-seen calls stay at most min(B × N_serving / N_published, 500 × N_serving) per second per Cell (target) ([decision path](09-traffic-management-and-resilience.md#decision-path)). Leases, as in Doorman ([source](https://github.com/youtube/doorman)), trade accuracy for fewer calls (OQ-scalability-and-distributed-state-1).

**Hot keys.** A key reaches the State Store at most min(offered, 2 × N_serving × ceiling) times per window (target) ([ADR-0008](../adr/0008-rate-limiting-local-bucket-and-gcra.md)); denials come from the per-Node over-limit cache. Since each locally admitted request runs GCRA (pack 8.8), a derived ceiling allows 2 × `requests` × N_serving / N_published calls per window. A key whose `requests` exceed 25% of one shard's calls, about 25,000 per second (hypothesis), SHOULD set [Traffic's](09-traffic-management-and-resilience.md#per-node-ceiling) `config.localOnly`, or else a declared per-Node ceiling, a split `config.key` or its own Cell. GCRA keys thus stay under 2 × 25% = 50% of a shard, leaving margin under the 70% script CPU target for a count lagging 40% (hypothesis). A `config.localOnly` key never runs GCRA, admitting at most N_serving × ceiling per window, even healthy (target). Validation warns with RZ-CFG-043 (stage J) about a `ratelimit` Policy without `localOnly` whose `config.key` is absent or reads no variable and that holds a `limits[]` entry above 25,000 requests per second (hypothesis): every request then calls one shard, and every Node can open its breaker for it.

### Distributed caches

The Response Cache and the Semantic Cache store on the Gateway's `stateStore.cache` connection when it is set, a deployment of its own, else on the Cell's State Store deployment beside the limit keys. Under `noeviction` a full shared deployment refuses writes, so Rate Limits fail open and every `closed` Token Budget in the Cell returns 503 ([Response caching](09-traffic-management-and-resilience.md#response-caching)); both caches therefore skip stores above memory watermarks there, and the Semantic Cache on `stateStore.cache` too. On the main connection the two share the store bytes that one memory reading admits. On `stateStore.cache` those rules bind the Semantic Cache alone, so Response Cache entries can fill that deployment past 70% of `maxmemory` (target), where the Semantic Cache stores nothing: size it for both.

While Response Cache entries share the main connection, its rules 1 to 3 apply there, and two rules bind operators: a Cell whose State Store holds `ai.token-budget` keys MUST NOT attach `cache`, and where N_serving can exceed 25 × N_c (hypothesis), `cache` MUST stay off unless `stateStore.cache` is set. Each activation of a Revision that attaches `cache` or `ai.semantic-cache` and a limit Policy type without `stateStore.cache` logs one warning, except on the `memory` driver, where neither cache takes what the counters need. On a dedicated `stateStore.cache` connection rule 1 applies and rules 2 and 3 are off, so its deployment fills up to `maxmemory`; it runs `noeviction` or `volatile-ttl`, and any other policy raises `state_store_eviction_policy` while a `cache` Policy uses it. The same bound holds for the Semantic Cache: one deployment MUST NOT hold both its entries and `ai.token-budget` keys, so a Cell that uses both sets `stateStore.cache`, where a full cache cannot make a Token Budget fail. A deployment with a Semantic Cache runs `noeviction` ([Semantic Cache](06-ai-llm-gateway.md#semantic-cache)).

Client-side caching stays off, as Redis advises for continuously incremented keys ([source](https://redis.io/docs/latest/develop/reference/client-side-caching/)); enabling it for cache reads later MUST cap each connection at 16 MiB and each Node at 64 MiB (target).

### Response Cache layout

The Response Cache's keys, fields and entries are a [layout](../engineering/04-release-versioning-and-compatibility.md#state-store-layout-changes) Nodes of two releases share, pinned by golden files in the packages that build them:

| Item | Form |
|---|---|
| Generation key | `rz:rc:{<hex U>}:gen`: a 128-bit random token as 32 lowercase hex characters, which the Node generates for each creation (`SET NX` by the first store) and each bump and passes as a script argument; creation, bump and every store under the token set its TTL to 26 h (target). A missing key makes every entry of the URI a miss, so eviction or expiry only costs hits |
| Partition | Hash `rz:rc:{<hex U>:<hex P>}` with `n`, `o` and, per variant, `t:<V>` and `e:<V>`; lease key `rz:rc:{<hex U>:<hex P>}:lease` |
| `n` | The `Vary` names, lower-cased, deduplicated, sorted by bytes and joined by `,` without spaces; empty without `Vary` |
| V | The SHA-256 of one record per name of `n`, in order: the name, `:`, then `-` when the request lacks the field, else `=` and its field lines joined by a comma and a space, each trimmed of leading and trailing spaces and tabs, then a line feed. Without names, V is the SHA-256 of the empty string |
| `o` | The variant digests in store order, at most 8 (target); a ninth store drops the oldest |
| `t:<V>` | The store's server time in milliseconds, less the time the write waited since the response arrived, which the Node passes; a refresh or replacement sets it the same way |
| `e:<V>` | A mark byte, then the entry, which, when the mark is 1, has a head before it and its tag behind it: the MAC of [Security](08-security-and-identity.md#secrets) rule 9 over the partition key, the field name, the head and the entry. The head is the byte 2, then the time the response arrived on the storing Node's clock, in Unix milliseconds, 8 bytes big-endian. A Node with the MAC key writes mark 1 and reads only mark 1 with a matching tag; a Node without it writes mark 0 and reads only mark 0; anything else is a miss, so keyed and key-less Nodes never serve each other's entries. The entry is a format byte, 3 for the response of a composition step and 1 for any other, then the generation token it was written under, which a lookup compares with the generation key, so no one without the MAC key can move an entry to another token, then the flags (bit 0 credentialed, bit 1 composition, bit 2 stored from a request with `Authorization`), the status, the initial age in milliseconds (RFC 9111 section 4.2.3), the Route name, the Upstream name (in format 3 the name of the step instead, and empty for any other response of a composition), the saved request's method, target in absolute form, whose fragment is the client's path where a Policy rewrote it, and header block, the response header block, without `Content-Length`, which serving sets from the body, and with `Date` set to the receipt time when it is missing or invalid, and the body to the end of the entry |

Integers and lengths are unsigned varints, names, the target and values length-prefixed byte strings, and a header block a field line count followed by name and value pairs, names in byte order and each name's lines in received order. A Node reads an entry whose format byte it does not know as a miss, and writes a newer format only once the Cluster's minimum Node version serves it.

Format 3 is the exception, which a Node writes at once. A Node of a release that does not know it misses, and stores its own answer over the entry in format 1. An entry of a composition in format 1 names no step, so it is [revalidated](09-traffic-management-and-resilience.md#response-caching) without validators. No format is 2, the byte that opens the head.

**Entry time.** Whoever can write to the State Store can change `t:<V>`, so a Node with the MAC key also checks it against the time in the head. The two may differ by 60 s, and neither may lie further than that ahead of the server's `TIME` (target), so a rewritten `t:<V>` makes an answer look at most 60 s younger than its head says. An entry that breaks either rule is a miss with a rate-limited WARN. A Node whose clock is more than 60 s off the server's (target) serves, stores and refreshes no entry (`RZ-STS-002`) and logs one too.

A Node with the MAC key writes the head at once, without waiting for the Cluster's minimum Node version. A Node of a release that knows no head reads its first byte as a format it does not know, and the entries that such a Node writes, whose tag is right but covers no time, are misses without a WARN. Nodes of both releases can therefore share a State Store: each stores its own answers over the other's.

### Semantic Cache layout

The Semantic Cache's keys, fields and entries are a [layout](../engineering/04-release-versioning-and-compatibility.md#state-store-layout-changes) too, pinned by golden files, except on the `memory` driver, whose entries never leave the Node. An entry has one form as an element of a Redis Vector Set and one as a hash that a valkey-search index covers:

| Item | Form |
|---|---|
| Index `<ix>` | The first 128 bits, as 32 lowercase hex characters, of the SHA-256 of the `AIModel`, the embedding `AIProvider` and the embedding model, each behind its length in 8 bytes, then the dimensions, 1 to 4,096 (target), in 8 more. Vectors of two indexes are never compared, so another embedding model or dimension starts an empty cache |
| Partition | `rz:sc:<ix>:{<hex N>}:<hex P>`, with N the SHA-256 of the principal and P that of everything else that splits the cache ([Semantic Cache](06-ai-llm-gateway.md#semantic-cache)). Every key of a principal shares its hash tag, so one script holds its caps |
| Entry name `<id>` | The first 128 bits of the SHA-256 of the vector, scaled to length 1, as little-endian 32-bit floats. A store with an equal vector replaces the entry, unless the one there is newer |
| Entry on Vector Sets | An element `<id>` of the Vector Set at the partition's key, added with `FP32`, `NOQUANT`, `M 16` and `EF 100`, whose attributes are `{"t":<t>,"s":<s>,"v":"<payload in base64>"}` |
| Entry on valkey-search | A hash `<partition>:<id>` with the vector `v`, the tag `p`, which is `<hex N><hex P>`, then `t`, `s` and the payload `e`; it expires by itself at `t` plus its TTL. The index `rz:sc:<ix>` covers the hashes under `rz:sc:<ix>:`: `v` as a `FLAT` vector field of `FLOAT32` values compared by `COSINE`, `p` as a `TAG` and `t` as a `NUMERIC` field |
| `t` | The server time in milliseconds when the completion ended: the store's `TIME`, less the time the write waited since then, which the Node passes |
| `s` | The bytes the entry counts for in its principal's cap and under the memory rules: 4 per dimension, 4 for every 3 of the completion, 1 KiB for the rest and what the entry MAC adds (target) |
| Payload | A mark byte, the entry and, when the mark is 1, its tag, written and read as in the [Response Cache](#response-cache-layout) but without a head, as the witness holds the time; the tag covers the partition's key and `<id>`, or the hash's key and `e`. The entry is a format byte, 1, the witness of a Node with the MAC key, eight usage counts and the cost in millionths of its currency as varints, the currency behind its length byte, and the completion |
| Order | Sorted set `<partition>:o` of `<id>:<s>:<t>`, scored by when each entry expires |
| Ledger | Hash `rz:sc:{<hex N>}:l` with the principal's entries `n`, its bytes `b` and, per partition, `<ix>:<hex P>` holding `<entries>:<bytes>`; sorted set `rz:sc:{<hex N>}:p` of the same partitions, scored by when their keys expire. Both live as long as the last of those partitions |
| Registry | Sorted set `rz:sc:indexes` of the valkey-search indexes, scored by when a Node may drop them |

**Similarity.** The similarity of two vectors is their cosine, a negative one counting as 0, rounded to five decimals, which is what `similarityThreshold` reads. Vector Sets give (1 + cosine) / 2 and valkey-search 1 minus the cosine, and the Node converts both; on the `memory` driver it computes the cosine itself. The engines compute in 32-bit floats, whose error stays under 0.000002 (hypothesis), so a threshold met exactly is a hit and equal vectors have the similarity 1.

**Lookup.** A lookup is one threaded read command, with a `TIME` behind it that decides the entry's age, on a [connection of its own](#state-client-and-rz-sts-error-codes). On Vector Sets it is a `VSIM` with `COUNT 1`, `WITHSCORES`, `WITHATTRIBS`, `EF 100`, `FILTER ".t >= <oldest>"`, `FILTER-EF 200` and an `EPSILON` from the threshold, so that a miss carries no entry. On valkey-search it is an `FT.SEARCH` for the nearest neighbor among the hashes with the partition's tag and a fresh `t`, with what is left of the call's timeout as its `TIMEOUT` and, in a cluster, `LOCALONLY`, since one shard holds the partition. The search of a Vector Set is approximate, though 400 searches among 10,000 entries missed none (hypothesis); valkey-search compares every entry of the partition.

**Store.** One script adds the entry, holds the caps, trims, and moves the expiry of the partition's keys to the TTL from then on, or to a later one that an entry still has. It reads before it writes, so a store at a cap changes nothing, and writes the entry first, so a server out of memory refuses it before anything changed. At most 64 expired entries of the partition go, and at most as many expired partitions leave the ledger (target); an entry that still lives never makes room for another. The script answers that the entry is stored, that a newer one with the same vector stays, that it had expired before the write came, or which cap it met. Keys that disagree with the ledger start anew, and entries of a longer earlier `cache.semantic.ttl` take the shorter one, 64 per store (target).

**Entry MAC.** To a Node with the MAC key of [Security](08-security-and-identity.md#secrets) rule 9 the State Store only proposes an entry: its score never makes a hit and never reaches the caller. The tag covers a witness that opens the entry. It holds the time the completion ended on the storing Node's clock, 8 bytes, and on Vector Sets a sketch of the vector: a scale of 4 bytes, then one byte per dimension with the square root of the value's share of the largest one. From the sketch, or on valkey-search from the hash's own vector, whose `<id>` must be the entry's, the Node computes the similarity that decides.

- **Accuracy.** valkey-search gives the exact similarity. The sketch gives it within 0.002 for 256 dimensions or more and similarities from 0.8 on (target), and exactly 1 for an equal vector; at 1,536 dimensions 99% of the errors stay under 0.001, while 8 dimensions at a similarity of 0.5 err by up to 0.006 (hypothesis). An entry nearer to the threshold than that can fall on either side: one above it may be a miss, and one below it is served only where the server also misstates its score.
- **Time.** `t` and the time in the witness may differ by 60 s, and neither may lie further than that ahead of the server's `TIME` (target), so a rewritten `t` keeps an entry for at most 60 s past its TTL. A Node whose clock is more than 60 s off the server's (target) serves no entry, stores none (`RZ-STS-002`) and logs a rate-limited WARN.
- **Cost.** Witness and tag take 40 bytes per entry on valkey-search and, in base64, 4/3 of 44 bytes plus one per dimension on Vector Sets: 2,108 bytes at 1,536 dimensions (target). A hit costs the Node about 3 µs more on Vector Sets and 5 µs more on valkey-search, whose reply then carries the vector, and a store on Vector Sets 11 µs (hypothesis).

**Indexes.** On valkey-search a Node creates the indexes of a Revision on every primary while it compiles the snapshot, before the swap. The first of several `FT.CREATE` wins and the other Nodes use its index; an index that covers other keys or compares vectors in another way is dropped and made anew. A lookup waits for its index within its timeout; an index the server refuses fails its calls with `RZ-STS-002` until the next try, 10 s later (target). `FT.CREATE` skips the scan of the keyspace, which took 10 s among 1,000,000 other keys (hypothesis), when the registry answers that it does not know the index. One it names is an index that this server lost, as after a restore, and the scan finds its entries again. A registry that does not answer, as while its primary loads its data, leaves that open, so the server scans too.

A Node enters an index in the registry once every primary holds it, renews it every hour until the server's time plus the TTL and 2 h (target), and in the same pass drops from every primary the indexes whose time has passed, such as that of a former embedding model. When the last Node with a Semantic Cache is gone, its indexes stay behind, empty once their entries expired: 0.3 MB each with valkey-search 1.2 and 2.3 MB with 1.3 (hypothesis). A Node that uses a Semantic Cache on the deployment later drops them, or an operator with `FT.DROPINDEX`.

The two engines differ in these points, measured on one server of 4 CPUs, with vectors of 1,536 dimensions, completions of 2 KiB and no entry MAC (hypothesis):

| | Redis Vector Sets | valkey-search |
|---|---|---|
| Servers | Redis 8.4.6 or newer | valkey-search 1.2 or newer on Valkey 9.0.1 or newer |
| Topologies | `standalone`, `cluster` and `sentinel` | The same; a cluster with or without the module's coordinator |
| Memory per entry | 10.0 KB (hypothesis) | 18.4 KB with 1.2, which holds each vector twice, 10.1 KB with 1.3 (hypothesis) |
| Lookup, p50 and p99 | 0.7 and 1.1 ms in a partition of 10,000 entries (hypothesis) | 0.6 and 1.2 ms in a partition of 1,000 entries; of 10,000 entries, 10.7 and 13.9 ms with 1.2, 6.2 and 8.3 ms with 1.3 (hypothesis) |
| 5 ms at p99 | Up to the cap of 10,000 entries (hypothesis) | Up to about 3,500 entries in a partition with 1.2 and 6,000 with 1.3 (hypothesis) |
| Store, p50 and p99 | 0.4 and 0.9 ms; 4.1 and 4.7 ms with 64 trims (hypothesis) | About 0.1 ms (hypothesis) |
| Full deployment | Refuses stores, answers lookups | Refuses both, `RZ-STS-002` |
| A slot that moves | The former primary answers `MOVED`: the lookup fails, and the slot map is read at once | The former primary answers misses until the next read of the slot map, 10 s (target) |

### Distributed sessions

Ruralz has no server-side session store:

| Session kind | Where state lives | When its Node is lost |
|---|---|---|
| Client identity | The credential | Nothing lost |
| Long-lived connections | The accepting Node | Clients reconnect; SSE resumes through `Last-Event-ID` ([source](https://html.spec.whatwg.org/multipage/server-sent-events.html)) |
| Upstream affinity | `ring-hash` on a CEL `hashKey` | Another Node picks the same Endpoint |
| Plugin-held sessions | State Store keys `rzplg:` | Any Node reads them |
| Ruralz Console sessions | Control Store | Any replica serves them |

Cookie affinity or a session Policy type is OQ-scalability-and-distributed-state-8; MCP servers that keep sessions use `ring-hash` on `consumer.name` ([Sessions and affinity](06-ai-llm-gateway.md#mcp-server)).

### Post-commit write queue

The queue holds 65,600 items and 101 MiB (target) in five classes capped in items and bytes; a full class drops only its own writes. A class's bytes count each queued write's retained memory: a fixed overhead per item, the Go type sizes of the write and its queue slot, about 310 bytes on a 64-bit Node (hypothesis), plus what the write holds, such as a refund's Quota name, a settlement with its charges, a cache store with its names and entry or a Plugin's key. The bytes bind before the items where entries are long, and in the invalidation class, whose 1 MiB hold about 3,300 writes; 16 MiB hold the 32,000 refunds, or as many settlements of one counter, and 4 MiB the 9,600 Plugin writes, with names and keys of usual length (hypothesis). Plugin writes take their own class, with the Environment name as `rzplg:` namespace (pack 8.7 rules 4 and 7). Sizes are fixed (OQ-scalability-and-distributed-state-4).

| Class | Capacity | Drain turn | On full |
|---|---|---|---|
| Quota refunds, Token Budget settlement | 32,000 items and 16 MiB (target) | First | Drop; over-charge, never under-charge |
| Cache invalidations | 6,400 items and 1 MiB (target) | Second | Drop; a failed write is retried once, then dropped |
| Cache stores | 16,000 items and 64 MiB (target) | Third, 4 of 5 turns (target) | Drop; counted as a skipped store |
| Plugin writes | 9,600 items and 4 MiB (target) | Third, 1 of 5 turns (target) | Drop per Plugin Policy |
| Semantic Cache stores | 1,600 items and 16 MiB (target) | A writer of its own | Drop; counted as a skipped store |

Eight writers per Node cycle through the turns of the first four classes, skipping empty ones, 64 writes per batch (target): an invalidation waits at most one settlement batch plus one in progress, and Plugin writes get one batch in 15 under saturation (target). A Plugin write is a `state_incr` of an i64 on a key of at most 256 bytes ([WASM plugin system](05-wasm-plugin-system.md)); larger values would first need a per-value cap.

A ninth writer drains the Semantic Cache stores alone, 8 per batch (target), since they go to another client: a server that is slow to insert vectors holds up no settlement or invalidation. Its 16 MiB hold 1,600 stores of 1,536 dimensions and a 3 KiB completion, or about 420 of the largest completion (hypothesis). The Filter that enqueued a store learns what became of it, stored, skipped at a cap, failed or dropped.

Writes to a shard with an open breaker, or not attempted (`RZ-STS-004`), drop at once; other failed writes are call errors, retried only for invalidations. On Drain the Node flushes once its requests have ended, for up to 1.9 s (target), and drops what is left, so that the last telemetry still counts it ([Drain timeline](../operations/02-zero-downtime-upgrades-and-hot-reload.md#drain-timeline-defaults)). Drops increment `ruralz_state_writes_dropped_total` by `kind`.

### State client and RZ-STS error codes

The State client is `rueidis` with auto-pipelining ([source](https://github.com/redis/rueidis)), one client per driver, created off the request path; `internal/statestore/redis` is its only importer. Per Node it keeps 2 pipelined connections per shard, opened by the maintenance loop when the shard first serves, so no call waits for a first dial, and redialed on demand once closed, plus up to 8 of the vector client below, which no Rate Limit, Quota, Response Cache or probe call uses (target), and at most 8,192 calls in flight across every driver (target): a request's call, a post-commit batch or a probe holds one slot from its send until its reply or a connection reset, not its caller's timeout, so a goroutine waits for the client while the caller waits only for its timeout. An excess call is skipped under `failureMode` (`RZ-STS-004`). Client-side caching and retries are off, so no call makes a second round trip, and a cluster command follows at most 3 `MOVED` or `ASK` replies.

| Topology | Client | Shards |
|---|---|---|
| `standalone` | `ForceSingleClient`: one endpoint, redialed on demand after a closed connection | The endpoint |
| `cluster` | Every seed is dialed at once, and the connection of one that answers late closes again. Slot map from any seed, read again every 10 s (target), after a redirect and after a closed connection: `rueidis` routes with `CLUSTER SLOTS`, or `CLUSTER SHARDS` on servers of version 8 or newer ([source](https://github.com/redis/rueidis/blob/main/cluster.go)), and the driver maps shards with `CLUSTER SLOTS`; a seed answering as a standalone server is refused, never used as a single client | Each primary; a slot without a known owner, before the first map or while slots are unassigned, falls to an unmapped shard |
| `sentinel` | Asks the sentinel seeds, then the sentinels they list, for `master_set`'s primary, authenticating with the URL's credentials, and checks it with `ROLE`; asks again on `+switch-master` and when its sentinel connection closes. Every 10 s (target) the driver asks the sentinel seeds itself, in order until one answers, each ask on a connection of its own and bounded by 1 s (target), dial included, and only when they name a primary other than the one the client sends to does it close the client's sentinel connections, so the client asks again and moves there: the client never checks the primary it holds with `ROLE` on a schedule, a check that would wait on a frozen or black-holed primary while holding up the `+switch-master` of the failover | The primary, whatever its address |

A Node refuses with `RZ-CFG-026` a URL that does not parse or does not fit `topology`: `addr` under `standalone`, a database under `cluster`, `master_set` outside `sentinel`, or a `sentinel` URL without one. It refuses with `RZ-CFG-042` what breaks a rule here or in [Security and identity](08-security-and-identity.md#transport-security): a scheme other than `redis`, `rediss`, `valkey` or `valkeys`; a parameter `rueidis` does not read, unnamed in the error since its name comes from the URL; `skip_verify`, `client_cache` other than `0`, `protocol` other than `3` and `max_retries` other than `0`; a parameter `rueidis` reads once given twice, or a database in both the path and `db`; a cleartext scheme beside its connection's TLS block (`stateStore.tls`, `stateStore.cache.tls`); and a URL naming a host other than a loopback literal (`localhost`, 127.0.0.0/8 in IPv4 form, `::1`; never decided by DNS) without a user name or a password, the secret resolver's check too. `dial_timeout`, `write_timeout` and `client_name` pass to `rueidis`. No error or log carries the URL: logs name shards `ss-<8 hex>` and classify errors without their text.

The driver dials every connection itself, without proxies, only to the URL's hosts and the servers their cluster or sentinels announce: paced per shard, at most 4 dials per second (target), each server address backing off after its own connect failures with full jitter, base 100 ms, cap 5 s (target), so the primary the sentinels promote is dialed at once rather than after the dead primary's backoff, the sentinel dials of one driver together; a dial the pacer refuses fails at once without touching the network and is no connect failure. Within the dial timeout, 5 s unless `dial_timeout` sets it, the dialer runs the `rediss://` handshake, verifying the server for the dialed host against its connection's TLS block's CA, else the system roots, and presenting its client certificate, then, except on a sentinel connection, which `HELLO` authenticates with the URL's credentials, sends `AUTH` and `SCRIPT LOAD` before the client takes the connection, so every connect, reconnect and failover loads the scripts before its first `EVALSHA`. A dial, TLS or load I/O failure counts toward the shard breaker's consecutive connect failures, and a sentinel dial's toward the primary's while no client exists, since calls then wait on it; an error reply does not.

A `READONLY` reply, from a primary a failover demoted, fails its call (`RZ-STS-002`) and closes the shard's connections, at most once per second per shard, logging at most once per 10 s: a `standalone` endpoint's redials reach the new primary, a cluster's closed connections request a slot map read, and under `sentinel` the sentinel connections close too, so the client asks the sentinels again. The redials keep the shard's reconnect pacing.

The `ruralz_v1.lua` library holds every script: the consumptive calls of one slot in order, stopping after the first deny (GCRA over every applied limit of a `ratelimit` Policy with server `TIME`, charging `config.cost` emission intervals and updating TATs only if all allow; `config.cost` Quota units, charged to the window server `TIME` picks from the Node's two candidates, an epoch-aligned window or a UTC calendar month; the amounts of each Token Budget, in windows picked alike, written with the reservation's record only once every call of the script allowed); refunds; settlements, which move the counters of a reservation from R to the charge and delete its record; stores under the fill lease, and refreshes, entry replacements and stale-window ends under the revalidation lease, each in two scripts, since the generation key and the partition hash to different cluster slots: a generation step on the generation key's shard, which checks that the key holds the entry's token, or, for a store whose lookup found no key, creates it with the Node's token (`SET NX`), then, only when that applied, the partition step; generation bumps to the token the Node passes; and [Semantic Cache stores](#semantic-cache-layout). Nodes run it only with `EVALSHA`; a Response Cache lookup is a pipelined `GET` of the generation key, `HMGET` of the variant's fields with its store time `t:<V>`, and `TIME` on the partition's shard ([Response caching](09-traffic-management-and-resilience.md#response-caching)), and a revalidation lease take `SET NX PX 5000`. Numbers cross as text, TATs with 17 significant digits, so every server decides as the `memory` driver does. `NOSCRIPT` fails its call (`RZ-STS-002`) and schedules a reload, single-flight per shard. A server answering `SCRIPT` as an unknown command or with `NOPERM` lacks the script command set: its script calls and writes are `RZ-STS-005` without a call, reads and lease takes still run, and the load is retried at each memory reading.

A per-shard breaker opens when 50% of at least 20 calls in 5 s fail, or after 5 consecutive connect failures; it half-opens after a uniform 1 to 3 s delay, admits one probe at a time and closes after 3 successes (target). A well-formed reply, a denial included, is a success; a timeout, recorded at the timeout, a connection error, an error reply or an unparsable reply is a failure. A half-open shard that sees no request probe for 1 s (target) is probed with `PING`, bounded by the Gateway's `stateStore.timeout`; the unmapped shard's probe is a client creation or a slot map read. A round trip counts each command for the shard that owned its key when the trip began, also when another slot map arrives meanwhile. Breakers log opening at WARN and closing at INFO.

Calls check, in order and without touching the network: a command set the shard lacks (`RZ-STS-005`), the per-request deadline or a zero timeout (`RZ-STS-004`), a closed driver (`RZ-STS-002`), an open breaker (`RZ-STS-003`), for a Semantic Cache lookup a free place on its shard's connections (`RZ-STS-004`), and the in-flight ceiling (`RZ-STS-004`). A round trip's timeout is the smallest of its calls', clamped before commit by the per-request deadline; a post-commit batch waits for its smallest write timeout.

The per-request deadline is the Route's largest `stateStoreTimeout`, spent only by the time the request's calls wait for the State Store. What passes between two calls, a body that arrives slowly or a declared remote call such as an embedding call, costs the next one none of its time.

Nodes read `INFO memory` per shard off the request path every 10 s, or every 1 s above 50% of `maxmemory`, retry a failed reading after 1 s and skip shards whose breaker is open (target). The readings drive the [memory rules](09-traffic-management-and-resilience.md#response-caching) of both caches, with N_c the published Node count, `stateStore.nodes` while there is none, and 1,000 without either (target), and the eviction policy behind `state_store_eviction_policy`. A shard admits no store before its first reading or while it reports `maxmemory` 0, which logs one WARN; a reading without `maxmemory_policy` makes the policy unknown, which raises no reason and logs one WARN.

The driver's maintenance loop runs every 250 ms, bounds each `SCRIPT LOAD`, `INFO memory`, `CLUSTER SLOTS` and connection-opening `HELLO` it sends by 1 s, spaces the slot map reads that closed connections request by at least 1 s, tracks at most 256 server addresses per driver and logs a repeated warning at most once per 10 s. `rueidis` learns of a primary that joined the cluster only from a redirected command or from its own read of the slot map. For each primary that the driver's slot map names and `rueidis` does not know, the loop therefore sends a command for one of its slots, at most once per second (target), and the `MOVED` reply makes `rueidis` connect, so the connections of that primary open and its memory is read before a call needs them.

Each call's duration in `ruralz_state_call_duration_seconds` carries a `zone` label, a closed enumeration whose values come from operator settings, never from requests (O5). The State client looks up the host of the server the call went to, the `standalone` endpoint, the shard's primary in the slot map or the primary the sentinels name, in its connection's `stateStore.zones` or `stateStore.cache.zones` ([Configuration model](02-configuration-model.md#gateway)), and compares that zone with the Node's `RURALZ_ZONE`: `same` when they are equal, `cross` when they differ, and `unknown` when the host has no entry or `RURALZ_ZONE` is empty. A failover, a slot map change or a sentinel answer moves a shard to its new primary's zone at once. SLO-GW-5 counts `zone="same"` calls only; [Latency budgets](#latency-budgets) gives the same-zone and cross-zone round trips.

A Hot Reload keeps a State client while its connection's driver, topology, URL and TLS block references are unchanged, so connections, breakers, scripts and `memory` counters survive it, rotated TLS block values reach new connections, a changed zone map labels every call from the new snapshot's first State Store call on, which follows the swap, and a changed `stateStore.nodes` counts from the memory reading after that call, while a snapshot that is never published changes neither; a change opens a new client before the swap, and the old one closes when its last snapshot is freed and its queued writes are written or dropped. A URL from an `env` secret changes only with a restart, since the Node reads its variables at start. A rotated value of a `file`, `kubernetes` or `vault` secret that differs from a connection's URL in use opens a new client for that connection at once, off the request path, as a changed URL does at a Hot Reload: calls and later writes move to the new client, which dials, authenticates and loads its scripts under the reconnect pacing, while a call in progress finishes on the old one, which closes once it ends and the writes queued for it are written or dropped. A value naming another deployment starts on empty counters and cache entries, as after a [State Store rebuild](../operations/04-high-availability-and-disaster-recovery.md#state-store-rebuild): each key may admit one extra limit per open window, Quota windows restart, up to 720 h (target), and the Response Cache starts cold. Nodes read every open client's status every 1 s (target) and after each change, for the State Store [degraded states](10-observability.md#degraded-states) and the `state_store` cleartext hop count.

**Vector client.** While a snapshot uses a Semantic Cache, the driver of its connection keeps a second `rueidis` client for that cache alone, with breakers, dial pacing, a slot map and sentinel connections of its own, so a slow search never delays the reply to a limit script. Per shard it holds one pipelined connection, for stores and its own commands, and 7 dedicated ones, each carrying one lookup at a time (target). A lookup that finds all 7 taken is not attempted (`RZ-STS-004`) and bypasses the cache, which caps the lookups of a Node.

A caller waits for the engine, the index, a connection and the reply together at most its timeout. The client itself gives a search up after 1 s (target) and replaces the connection, whose reply nobody reads. After a connection loss the first lookup connection comes back first, the stores' one next and the other 6 last, and an idle connection proves its server alive every 10 s (target).

The client learns what each server offers from the server: the versions of `INFO server`, on Valkey that of the module in `INFO modules`, then the command of a lookup, sent for a key or an index that does not exist. It asks on every new connection, opens one once the last has ended, and asks a server without vector search again every 10 s (target), so a failover to another server and back shows at once. Redis below 8.4.6, Valkey below 9.0.1 or without valkey-search 1.2, Dragonfly and a server that refuses this user `INFO` or the command offer none: lookups and stores then fail with `RZ-STS-005` without a call, and the Node reports `semantic_cache_unsupported`. Another `run_id` is another server, on which the Node creates its indexes again. The `memory` driver has no vector client, since it [searches in the Node](06-ai-llm-gateway.md#semantic-cache).

Pack 8.6 assigns `STS` here: a State Store call failed or timed out under `failureMode: closed`, never a decision. Before commit, codes take pack 8.10's status in the [Data plane](03-data-plane.md#error-response-format) format: in a request Phase 503, or 401 for a `plugin` Policy of Filter class auth and 403 for class authz; in a response Phase, where a Plugin may call `state_get`, 502 replaces the response.

| Code | Status | Meaning |
|---|---|---|
| RZ-STS-001 | Per pack 8.10 | The call exceeded `stateStoreTimeout` or the remaining per-request deadline |
| RZ-STS-002 | Per pack 8.10 | Connection error, error reply (such as out of memory or `NOSCRIPT`), unparsable reply, a Semantic Cache index the server lacks or, with the entry MAC key, a cache entry to store while the Node's clock is more than 60 s off the server's (target) |
| RZ-STS-003 | Per pack 8.10 | Skipped: the shard's State client breaker was open |
| RZ-STS-004 | Per pack 8.10 | Not attempted: the per-request deadline was spent, the in-flight ceiling full or every lookup connection of the shard taken |
| RZ-STS-005 | Per pack 8.10 | The deployment lacks a command set the Policy needs, such as vector search |

## Consistency and accuracy bounds

Bounds hold per Cell. N_serving counts serving Nodes, N_published is the published count, N_frozen one frozen by a Ruralz Control outage, N_countless the Control-mode Nodes without a count, "ceiling" one `limits[]` entry's per-Node ceiling and `requests` its Cell-wide limit per `window`.

**Global quota accuracy bound (target).** For a `quota` Policy (`unit: requests`) in one Cell, with a healthy State Store, no failover and no pending layout switch, admission is at most `limit` units per window or calendar month, 0% over-admission (target), as each request's `config.cost` units are reserved atomically. The failover and layout-switch rows below add to it. Quotas in tokens or currency and budgets on other keys (`ai.token-budget`) follow the Token Budget rows; across R Cells the total is at most R × these, or the sum of the [shares](#regional-versus-global-quotas) of a divided Quota (target). Dropped refunds only under-admit, raising `RuralzStateWritesDropped` ([Observability](10-observability.md)).

| Mechanism | Condition | Bound |
|---|---|---|
| Rate Limit | Healthy State Store, key with a GCRA answer | `requests` per `window` sustained, 2 × `requests` in one window with τ of one window (target) |
| Rate Limit | Healthy, first-seen key past the budget | At most N_serving × ceiling per window during its 10 s local-only entry (target) |
| Rate Limit | Client pinned to one Node | One ceiling per window: under-admission only (target) |
| Rate Limit | `config.localOnly` Policy's key | At most N_serving × ceiling per window, healthy or not (target) |
| Rate Limit, fail-open | Declared ceiling | At most N_serving × ceiling per window, pack 8.8 (target) |
| Rate Limit, fail-open | Derived ceiling | At most N_serving × max(1, 2 × `requests` / N_published) per aligned window (target): 10 per `1s` admits 100 per second on 100 Nodes, 1,000 on 1,000 (target) |
| Rate Limit, fail-open | Scale-out while the count lags | That formula: 20 × `requests` for about 34 minutes from 10 to 100 Nodes (hypothesis) |
| Rate Limit, fail-open | Control-mode Node without a count | N_countless × max(1, `requests` / 100) per window, plus the counted Nodes' share (target): 10 × `requests` from 100 restarted Nodes at 10 per second (hypothesis) |
| Rate Limit, fail-open | Count frozen by a Ruralz Control outage | At most N_serving × max(1, 2 × `requests` / N_frozen) per window; 20 × `requests` after a 10 to 100 scale-out (hypothesis) |
| Rate Limit, fail-open | File mode without a ceiling | At most N_serving × `requests` per window (target) |
| Every limit | `memory` driver, several Nodes | N_serving × each limit; Nodes warn (pack 8.8) (target) |
| Rate Limit, Quota | Failover with replication lag L | L × the key's admitted rate extra, 100 at 1,000 per second and 100 ms lag; a key first written within the lag restarts with a full τ, up to `requests` extra (hypothesis) |
| Rate Limit | Node restart | At most one extra ceiling per key per restarted Node (target) |
| Quota | State Store failing, `open` | Unmetered; such Routes SHOULD also carry a `ratelimit` |
| Quota | Dropped refunds | Over-charge by the drops only (target) |
| Quota | `limit` changed by a Revision within a window | The larger of both limits: what was counted stays counted (target) |
| Quota, Token Budget | Cell evacuation or active-standby failover | One extra `limit` per receiving Cell per open window, up to 720 h (target) |
| Token Budget | Healthy, `closed` | Overshoot at most the sum of input-estimate errors across concurrent requests, plus (attempts − 1) × R per concurrent request, plus hidden reasoning above C on `gemini`, plus what a Semantic Cache hit under `chargeHits: true` costs above R; SM-10, owned by [AI/LLM gateway](06-ai-llm-gateway.md#settlement) (hypothesis) |
| Token Budget | Dropped settlement, crash, or a lost reply whose release overtook the reservation | Over-charge of R minus usage each (target) |
| Token Budget | Failover with lag L | Over-spend up to L × reserved tokens per second per key (hypothesis) |
| Response Cache | Dropped invalidation | Stale variant up to 25 h (target) |
| Caches | Dropped store or failing State Store | Misses only (target) |
| Quota layout switch | Node without the switch signal | Up to 2 × `limit` for one window per such Node ([Release, versioning and compatibility](../engineering/04-release-versioning-and-compatibility.md#state-store-layout-changes)) (hypothesis) |

Scripts read server `TIME`, so Node clock skew up to half a window does not matter (target); with the entry MAC key both caches allow 60 s ([Response Cache](#response-cache-layout), [Semantic Cache](#semantic-cache-layout)) (target). With OQ-release-versioning-and-compatibility-9 option (a), a Control Stream field, the layout-switch bound applies only to detached Nodes.

## Multi-region

Multi-region is Planned (M4: Multi-region); single-Region Cells work without it. Pack 8.13 fixes the rules: no request crosses a Region to reach a State Store, and each Region's Nodes resolve their own `stateStore.url` through `secretRef`, so Regions share one Revision.

### Topologies

| Topology | Layout | State behavior |
|---|---|---|
| Single Region | One or more Cells and the voters | Exact per-Cell limits |
| Active-active | One Cell per Region, one Environment, or one per Region for [divided Quotas](#regional-versus-global-quotas), geo steering | R × each limit, or the sum of the shares |
| Active-standby | A warm Cell in a second Region after DNS failover | Counters start empty: one extra limit per open window (target) |
| Region-pinned tenants | Consumers steered to a home Region by hostname, [which alone serves them](#regional-versus-global-quotas) | Exact per tenant |
| File-mode Regions | Each Region pulls one signed Revision from an OCI mirror | As active-active |

**Home Region loss.** Voters share the home Region (pack 8.13), so losing it stops Enrollment and Rollouts everywhere (`RZ-CP-004`). Survivors serve their active Revisions but new Nodes stay not ready, so each active-active Region SHOULD be pre-provisioned for R / (R − 1) times its peak share (target): 100% of global peak each with two Regions. Nodes that may be rescheduled MUST keep `${RURALZ_DATA_DIR}` on persistent storage, since an `emptyDir` pod loses its identity and Last-Known-Good (OQ-scalability-and-distributed-state-7).

Divided shares stay as rendered, so moved Consumers get only the surviving share, and Region-pinned tenants of the lost Region are refused, until Ruralz Control returns and rolls out another Revision. Recovery runs `ruralz control restore` from a `ruralz control backup` in a surviving Region, which opens a new `storeEpoch` and may make Nodes re-enroll ([backup and restore](04-control-plane-and-gitops.md#backup-restore-and-postgres)); runbooks: [High availability and disaster recovery](../operations/04-high-availability-and-disaster-recovery.md).

*Figure 4: multi-region topology; no State Store edge crosses a Region.*

```mermaid
flowchart TB
    git["Git repository"]
    gdns["Geo DNS or anycast steering"]
    subgraph ra["Region eu-west-1, home Region"]
        ctl["Ruralz Control: three Raft voters"]
        subgraph ca["Cell: Cluster prod-eu-west"]
            la["L4 load balancer"]
            na["Nodes"]
            sa["State Store eu"]
        end
        upa["Upstreams and AIProviders in eu"]
    end
    subgraph rb["Region us-east-1"]
        rly["Regional Ruralz Control relay, Planned (M4: Multi-region)"]
        subgraph cb["Cell: Cluster prod-us-east"]
            lb["L4 load balancer"]
            nb["Nodes"]
            sb["State Store us"]
        end
        upb["Upstreams and AIProviders in us"]
    end
    git -.->|"fetch"| ctl
    gdns --> la
    gdns --> lb
    la --> na
    lb --> nb
    na --> sa
    nb --> sb
    na --> upa
    nb --> upb
    na -.->|"Control Stream 8091"| ctl
    nb -.->|"Control Stream 8091 to the relay"| rly
    nb -.->|"direct Control Stream before the relay, or while it is lost"| ctl
    rly -.->|"relay feed and content fetch on 8092"| ctl
```

### Regional versus global quotas

A Quota is exact inside one Cell and knows nothing of another one: Regions share no counter. What a Consumer may spend across all Regions therefore follows from the `limit` that each Region has for it, and three patterns set those:

| Pattern | How | Accuracy | Status |
|---|---|---|---|
| Regional (default) | Nothing to configure: a shared Revision gives every Region the same `limit` | At most `limit` per Region, so R × `limit` globally (target) | Planned (M4: Multi-region) |
| Divided | One Environment per Region renders the Consumer quota `limit` from `${VAR}` | At most its share per Region, so the sum of the shares globally (target); shares never borrow | Planned (M4: Multi-region) |
| Home Region | Region-pinned tenants, which only the home Region serves | At most `limit`, exact in the home Cell, and nothing in any other (target) | Planned (M4: Multi-region) |
| Leased global budget | A home Region leases allowances to others | Bounded by lease size and refresh | OQ-scalability-and-distributed-state-5 |

Enforcement is per Cell, so R counts Cells: a Region with two of them counts twice. Each quota of a Consumer has a pattern of its own: its requests may be divided while its tokens stay Regional.

What decides between the three:

| Aspect | Regional | Divided | Home Region |
|---|---|---|---|
| Choose it when | Every Region may admit a full `limit`, as when it protects what stands behind that Region | The global allowance has to hold, and the clients spread over the Regions as the shares do | The global allowance has to hold and one Region may need all of it, and every client of the tenant can go there |
| One Region has used up its part | It denies until the window ends; the others still admit theirs | The same: what another share has left stays there | It denies until the window ends, and no other Region admits anything |
| A Region is lost | Nobody gets its `limit`: each survivor admits its own, whoever comes | Nobody gets its share: each survivor admits its own, also to the Consumers that move there | Its tenants are refused until a new Revision gives them another home, where their counter starts at zero |
| What to configure | Nothing | An Environment per Region, and a variable for each divided quota | An Environment with an overlay of its own per Region, or an `authz.cel` rule that reads `region` |

**One window in two Regions.** A [window](09-traffic-management-and-resilience.md#quotas) has the same UTC start everywhere, and the clock of its own State Store tells a Region when it is in the next one. Around the end of a window, two clocks that differ leave one Region in the new window and the other still in the old one, each at most its own `limit` in either. A request just before the end of a window and one just after it count in two windows, so a Consumer may spend all of one and then all of the next, in several Regions as in one.

**A share that changes.** The key of a counter names the Consumer quota, its window and the value of `config.key`, the Consumer by default, but never the `limit`. So a Revision that changes a share within a window keeps what was counted: a raised share admits the difference, and one lowered below the count admits nothing until the window ends. While the Rollout runs, the Nodes on either Revision charge that one counter, so the Cell admits at most the larger share. A quota with another `window` or another name is another counter, which starts at zero.

Regions promote separately, so a commit that lowers one share and raises another changes the two in no order. To move a part of a share, an operator therefore lowers the one first and raises the other once that Rollout is complete. The allowance then holds from the next window on; in the open one it can be passed by what the lowered Region had admitted beyond its new share. That also holds for a survivor's share raised after a Region was lost.

**A lost State Store.** A Region whose State Store is away applies the Policy's `failureMode` and tells no other Region: `open` admits [unmetered](#consistency-and-accuracy-bounds), `closed` denies. Once the State Store is back with its data, the Region goes on where it stopped, without what passed unmetered. One that lost its data starts the open window again, one extra `limit` or share (target).

**A tenant in the wrong Region.** DNS brings a tenant to its home Region, and only the configuration keeps its Quota there. A mistake in DNS, or a client that holds on to an old address, takes the tenant to another Region by its own hostname; under a shared Revision it finds its Route and its Consumer there, and may spend another `limit`. For the Quota to stay exact, no other Region may serve the tenant. Where all Regions run one Revision, an `authz.cel` rule that compares `region`, the Region of the Node, with that of the tenant refuses it in every other one (403 `RZ-AUTH-010`) before a Quota counts the request ([A tenant of one Region](08-security-and-identity.md#a-tenant-of-one-region)). Otherwise a tenant MUST be in the Revision of its home Region alone: every Region has an Environment with an overlay of its own, and the Consumer of the tenant and the Route for its hostname are in the overlay of its home Region. The other Regions then have no Route for the hostname (404 `RZ-RT-001`) and no Consumer for the key on any other Route (401 `RZ-AUTH-002`), and count nothing.

An Environment selects one overlay, so what the Regions share stays in the base. `overlays/prod-eu/tenant-globex.yaml`, for an Environment `prod-eu` that sets `overlay: prod-eu`, pins a tenant to that Region:

```yaml
apiVersion: ruralz/v1beta1
kind: Consumer
metadata:
  name: tenant-globex
spec:
  tier: gold
  credentials:
    apiKeys:
      - name: primary
        hash: "sha256:01b633a74f696ddf7e5ff1012bf2563121be70252e41990d91f27a66a34c7b57"
  quotas:
    - name: daily-requests
      unit: requests
      limit: 1000000                    # the whole allowance
      window: 24h
---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: tenant-globex
spec:
  match:
    hosts: ["globex.shop.example"]      # resolves to eu-west-1 alone
    path: {prefix: /}
  policies:
    - name: apikey-partner
    - name: quota-partner-daily
  upstreams:
    - name: orders
```

To move a tenant, an operator takes it out of one overlay and, once that Rollout is complete, adds it to the other one. Its counter there starts at zero: one extra `limit` for the open window (target).

### Divided Quota example Bundle

`examples/multi-region/divided-quota-bundle/` gives a partner 1,000,000 requests a day, divided between two Regions:

- **The shares.** `daily-requests` has its `limit` from a variable, 600,000 in the Environment `prod-eu` and 400,000 in `prod-us`. The variable has no default, so an Environment that does not set it fails (RZ-CFG-010) before a Region gets a share that nobody gave it.
- **One counter in each Region.** Both Routes of the partner carry `quota-partner-daily`, so an order and a chat completion count against the same share.
- **Tokens stay Regional.** `daily-tokens` is the same in both Environments, so each Region allows all of it.
- **One overlay.** Both Environments select `overlays/prod/`, so that the Regions differ in nothing but the share.

It serves as it is once the hash of the partner's key and the network of the load balancer are the operator's. The Nodes of each Region have the URL of their own State Store in `RURALZ_STATE_STORE_URL` and the key of the AI provider in `RURALZ_SECRET_ANTHROPIC_KEY`. With Kubernetes objects, where a `limit` holds [no `${VAR}`](02-configuration-model.md#kubernetes-mapping), each Environment has a namespace of its own instead, whose Consumer holds its share as a number.

`consumers/partner-acme.yaml` and `policies/quota-partner-daily.yaml`, the Consumer with its two quotas and the Policy that enforces the divided one:

```yaml
apiVersion: ruralz/v1beta1
kind: Consumer
metadata:
  name: partner-acme
  labels:
    partner: acme
spec:
  tier: gold
  credentials:
    apiKeys:
      - name: primary
        hash: "sha256:d1bec0f9342e5607570b2636ed0256023b13be7d7d4bb45e1bed3cfee80dc1b6"
    jwt:
      - issuer: https://login.acme.example
        subject: acme-integration
  quotas:
    - name: daily-tokens                     # the same in both Environments: token-budget-partner names it
      unit: tokens
      limit: 2000000
      window: 24h
    - name: daily-requests
      unit: requests
      limit: ${PARTNER_ACME_DAILY_REQUESTS}   # rendered per Environment, one Environment per Region
      window: 24h
  tags: [partner, eu]
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: quota-partner-daily}      # attach to the partner Routes
spec:
  type: quota
  config:
    consumerQuota: daily-requests            # the Consumer quota with unit requests
```

`control/environments.yaml` and `control/clusters.yaml`, beside the Bundle in `examples/multi-region/`, are applied to Ruralz Control:

```yaml
apiVersion: ruralz/v1beta1
kind: Environment
metadata:
  name: prod-eu
spec:
  overlay: prod
  variables:
    PARTNER_ACME_DAILY_REQUESTS: "600000"    # 60% of a 1,000,000 global allowance
---
apiVersion: ruralz/v1beta1
kind: Environment
metadata:
  name: prod-us
spec:
  overlay: prod
  variables:
    PARTNER_ACME_DAILY_REQUESTS: "400000"
---
apiVersion: ruralz/v1beta1
kind: Cluster
metadata:
  name: prod-eu-west
spec:
  environment: prod-eu
  region: eu-west-1
---
apiVersion: ruralz/v1beta1
kind: Cluster
metadata:
  name: prod-us-east
spec:
  environment: prod-us
  region: us-east-1
```

`routes/partner.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: partner-orders
spec:
  match:
    hosts: ["api.shop.example"]
    path: {template: "/partner/v1/orders/{orderId}"}
    methods: [GET]
  policies:
    - name: apikey-partner
    - name: quota-partner-daily         # charges the share of the Region that serves the request
  upstreams:
    - name: orders
  timeout: 5s
---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: support-chat
spec:
  match:
    hosts: ["api.shop.example"]
    path: {exact: /v1/chat/completions}
    methods: [POST]
  policies:
    - name: apikey-partner
    - name: quota-partner-daily         # one counter for both Routes
    - name: token-budget-partner
  upstreams:
    - name: llm
  timeout: 120s                         # long-running streamed completions
```

`policies/partner.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: apikey-partner}
spec:
  type: auth.api-key
  config: {header: x-api-key}           # names the Consumer
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: token-budget-partner}
spec:
  type: ai.token-budget
  failureMode: closed
  stateStoreTimeout: 30ms
  config:
    consumerQuota: daily-tokens         # the Consumer quota with unit tokens
```

`ruralz.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: edge
spec:
  listeners:
    - name: http
      protocol: http                    # the load balancer in front of the Nodes ends TLS
      port: 8080
  trustedProxies: ["10.0.0.0/8"]        # its network
  admin:
    port: 9901
  stateStore:
    driver: redis
    # Runtime value: the Nodes of each Region read the URL of their own State Store.
    url: {secretRef: {provider: env, name: RURALZ_STATE_STORE_URL}}
    timeout: 50ms
```

`upstreams/services.yaml` and `ai/models.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: orders
spec:
  protocol: http
  endpoints:                            # a name that each Region resolves to its own service
    - address: "orders.shop.svc:8080"
  retries: {attempts: 2, perTryTimeout: 1s}
  circuitBreaker: {consecutiveFailures: 5, openDuration: 30s}
  timeout: 3s
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: llm
spec:
  protocol: ai
  ai:
    surface: openai                     # OpenAI-compatible facade
    models:
      - name: support-chat              # the AIModel clients may request
---
apiVersion: ruralz/v1beta1
kind: AIModel
metadata:
  name: support-chat
spec:
  strategy: fallback
  candidates:
    - name: primary
      provider: anthropic-prod
      model: claude-sonnet-4-5
  limits: {maxInputTokens: 32000, maxOutputTokens: 2048}
---
apiVersion: ruralz/v1beta1
kind: AIProvider
metadata:
  name: anthropic-prod
spec:
  dialect: anthropic
  credentials:
    apiKey: {secretRef: {provider: env, name: RURALZ_SECRET_ANTHROPIC_KEY}}
```

`overlays/prod/scale.yaml`, which both Environments select:

```yaml
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: orders
spec:
  retries:
    attempts: 3                         # scalar replaced; the other retry field kept
  circuitBreaker:
    consecutiveFailures: 10
```

Each Environment renders its own Revision, so Regions promote separately. Run from `examples/`, `ruralz bundle diff` shows that the two differ in the share alone:

```bash
ruralz bundle diff ./multi-region/divided-quota-bundle ./multi-region/divided-quota-bundle \
  --environments ./multi-region/control/environments.yaml --from-env prod-eu --to-env prod-us
```

```text
ruralz bundle diff: rev-1e01bacbcef7 -> rev-cc4627b0d92e (environment: prod-eu -> prod-us)

~ Consumer/partner-acme                         consumers/partner-acme.yaml  [traffic]
    ~ spec.quotas[name=daily-requests].limit: 600000 -> 400000

1 resource changed: 0 added, 0 removed, 1 modified; 0 Route chains changed; impact: traffic
```

`examples/tests/divided-quota-eu.yaml`, the cases of `prod-eu` for `ruralz test run` ([Test case format](../reference/01-cli-and-api-surface.md#test-case-format)):

```yaml
format: ruralz.test.v1
name: divided-quota-eu
cases:
  - name: refuses a partner without a key
    request:
      method: GET
      path: /partner/v1/orders/4711
      headers: {host: api.shop.example}
    expect:
      status: 401
      json: {code: RZ-AUTH-001}
  - name: counts an order against the share of prod-eu
    request:
      method: GET
      path: /partner/v1/orders/4711
      headers:
        host: api.shop.example
        x-api-key: {file: ./partner-acme.key}   # read at run time, never inlined
    expect:
      status: 200
      headers: {ratelimit-policy: '"quota-partner-daily";q=600000;w=86400'}
```

`examples/tests/divided-quota-us.yaml`, that of `prod-us`:

```yaml
format: ruralz.test.v1
name: divided-quota-us
cases:
  - name: counts an order against the share of prod-us
    request:
      method: GET
      path: /partner/v1/orders/4711
      headers:
        host: api.shop.example
        x-api-key: {file: ./partner-acme.key}
    expect:
      status: 200
      headers: {ratelimit-policy: '"quota-partner-daily";q=400000;w=86400'}
```

The last case of each sends an order on, so it needs the service at `orders.shop.svc:8080`. The cases run from `examples/` with the key of the AI provider in the environment and the key of the partner, whose hash the Bundle holds, in `tests/partner-acme.key`, which Git ignores:

```bash
ruralz test run --bundle ./multi-region/divided-quota-bundle --memory-state-store \
  --environments ./multi-region/control/environments.yaml --env prod-eu ./tests/divided-quota-eu.yaml
ruralz test run --bundle ./multi-region/divided-quota-bundle --memory-state-store \
  --environments ./multi-region/control/environments.yaml --env prod-us ./tests/divided-quota-us.yaml
```

### Geo and data-residency routing

Geo DNS, anycast or clients choose the Region, a router AWS advises keeping simple ([source](https://docs.aws.amazon.com/wellarchitected/latest/reducing-scope-of-impact-with-cell-based-architecture/cell-routing.html)). Inside Ruralz:

1. Counters and cache entries stay in the Cell's State Store.
2. `authz.geoip` refuses clients by country before any State Store call.
3. Provider Fallback never leaves the residency class ([AI/LLM gateway](06-ai-llm-gateway.md#data-residency-routing)); a Route splitting candidates on residency MUST NOT attach `ai.semantic-cache` unless each `AIModel` it serves sets `allowedRegions`, which a Node checks against its `RURALZ_REGION`.
4. Upstreams cross Regions only through configured Endpoints.
5. Telemetry and access logs follow the serving Node's Region.

### Cross-region configuration sync

One Revision per Environment reaches every Region over the Control Stream ([ADR-0007](../adr/0007-control-stream-protocol.md)). Remote Nodes dial the home Region, or a read-only [regional relay](04-control-plane-and-gitops.md#the-regional-relay) in their own, Planned (M4: Multi-region). One [feed](04-control-plane-and-gitops.md#relay-feed) then crosses between the Regions, and each Revision once, whatever the number of Nodes behind the relay. Nodes whose relays are all lost dial the home Region when that is their [second address](04-control-plane-and-gitops.md#a-second-address). Nodes verify signatures end to end, so a relay cannot forge configuration.

Clusters of one Environment promote one at a time, so a bad Revision passing one Region's canary meets the next.

### Latency budgets

| Path | Budget |
|---|---|
| Same-zone State Store GCRA round trip, p99 | 1 ms or less (hypothesis), SLO-GW-5 in [Observability](10-observability.md) |
| Cross-zone State Store round trip in one Region, p99 | 2 ms or less (hypothesis) |
| `stateStoreTimeout` on latency-sensitive Policies | 5 to 10 ms, at least five times the p99 (target) |
| State Store round trip across Regions | Not allowed (pack 8.13) |
| Raft round trip between voters | About 100 ms or less (hypothesis) |
| Control Stream across Regions | Rollouts only, no request-path budget |
| Round trip between a regional relay and the home Region, Planned (M4: Multi-region) | 500 ms or less with Raft, 5 s or less with the `postgres` driver, half of what a replica takes to count as [stale](04-control-plane-and-gitops.md#the-age-of-a-relays-state) (target) |

## Cells and blast radius

A Cell (pack 8.13) is the bulkhead AWS extends to cell-based architecture ([source](https://docs.aws.amazon.com/wellarchitected/latest/reducing-scope-of-impact-with-cell-based-architecture/reducing-scope-of-impact-with-cell-based-architecture.html)). Every Node of a Cluster MUST resolve the same State Store, so a Cluster lives in its `Cluster.spec.region`; detecting violations is OQ-scalability-and-distributed-state-9.

### Cell sizing

AWS advises capped cell sizes with a known maximum throughput ([source](https://docs.aws.amazon.com/wellarchitected/latest/reducing-scope-of-impact-with-cell-based-architecture/cell-sizing.html)). A Cell that would exceed a ceiling splits in two:

| Ceiling | Value |
|---|---|
| Nodes per Cell | 1,000 (target) |
| State Store shards per Cell | 16 (target) |
| State Store calls per second per Cell | 800,000, [50%](../operations/03-capacity-planning.md#state-store-sizing) of 16 shards at about 100,000 each (hypothesis); Valkey 8 measured 1.19 million `SET` per second ([source](https://valkey.io/blog/unlock-one-million-rps-part2/)) |
| State Store memory per shard | 70% of `maxmemory` steady state (target) |
| Tenants per Cell | At most 10% of tenants in deployments of ten or more Cells (target) |

### Failure containment

| Failure | Blast radius |
|---|---|
| One Node or zone | Its in-flight requests and connections; a zonal primary until failover |
| State Store slow, down or full | One Cell: Rate Limits open, Quotas unmetered, caches bypassed, `closed` Token Budgets reject |
| Hot key | One shard: every Node's breaker for it opens and co-tenant keys apply `failureMode` |
| Ruralz Control down, its quorum lost or the database of its Control Store away | Management of every Cell it serves; no request errors; fail-open accuracy degrades by N_serving / N_frozen |
| Region lost | Its Cells; survivors count alone, up to R × each limit, or their own shares of a divided Quota |
| Home Region lost | Its Cells and Ruralz Control everywhere: survivors keep only pre-provisioned capacity and Divided shares ([Home Region loss](#topologies)) |
| Bad Revision | The canary Nodes of one Cluster |

Evacuating a Cell shifts DNS or anycast weight; receiving Cells start with empty counters, allowing one extra limit per open window, provider spend included ([bounds](#consistency-and-accuracy-bounds)). Spend-bearing Quotas SHOULD use Region-pinned tenants or the Divided pattern; carrying counters over is OQ-scalability-and-distributed-state-16.

## Limits and bottlenecks

### Per-Node limits

Each row's owner fixes its value and wins on conflict; [Bounded resources](03-data-plane.md#bounded-resources) holds the rest of a Node's request-path ceilings.

| Limit | Per-Node value | Owner | When reached |
|---|---|---|---|
| Client connections | 20,000 (target) | [Data plane](03-data-plane.md#bounded-resources) | Each listener holds the connection it accepted until a slot frees; the kernel queues the rest |
| In-flight units | 20,000 (target) | Data plane | 503 `RZ-RT-005` |
| Buffered bytes | 512 MiB proposed default (target) | [Configuration model](02-configuration-model.md#body-buffering-and-limits) | 503 `RZ-RT-004`; tees skip |
| Rate-limit key table | 1,048,576 entries, about 64 MiB (target) | [Traffic management](09-traffic-management-and-resilience.md#decision-path) | CLOCK eviction |
| Local-only key segment | 131,072 entries (target) | Traffic management | CLOCK eviction |
| Quota denial cache | 65,536 entries, about 4 MiB (target) | This document | CLOCK eviction |
| First-seen GCRA budget | min(500, B / N_published) per second, else 200 (target) | Traffic management | Later keys take 10 s local-only entries |
| Balancer structures | 256 MiB (target) | Traffic management | Weighted `random` fallback |
| Response Cache hot-entry layer | 64 MiB (target) | Traffic management | LRU eviction |
| Response Cache on the `memory` driver | 64 MiB of entries, 524,288 keys (target) | Traffic management | Stores refused |
| Semantic Cache entries on the `memory` driver | 64 MiB (target) | [AI/LLM gateway](06-ai-llm-gateway.md#semantic-cache) | LRU eviction |
| Post-commit write queue | 65,600 items and 101 MiB: 16, 1, 64, 4 and 16 MiB per class (target) | This document | Drop per class |
| State Store calls in flight | 8,192 (target) | This document | `failureMode` without a call |
| State Store connections per shard | 2 pipelined plus 8 of the [vector client](#state-client-and-rz-sts-error-codes) (target) | This document | Semantic Cache lookups skipped |

Data plane sums worst-case Node memory at about 19 GiB plus snapshots on a 32 GiB Node (hypothesis); these limits add at most about 490 MiB: keys 64, balancers 256, hot-entry layer 64, queue 101 and Quota denials 4 MiB (target). On the `memory` driver the Response Cache and the Semantic Cache add 64 MiB each (target).

### Cell and Cluster bottlenecks

| Resource | Capacity | Symptom | Mitigation |
|---|---|---|---|
| Shard script throughput | About 100,000 calls per second (hypothesis) | Breakers open | More shards, declared ceilings, shared scripts |
| One hot key | One shard; up to 2 × `requests` calls per window | Every Node's breaker for it opens | `config.localOnly` above 25% of a shard, about 25,000 per second (hypothesis); RZ-CFG-043 warns about a constant key |
| Connections per shard | 10 × N_serving, 10,000 at 1,000 Nodes (hypothesis) | Refused connections | Server client limit above 10 × N_serving, a MUST above 900 Nodes (target) |
| First-seen budget B | 20,000 calls per second per Cell (hypothesis) | New keys run on local-only entries | Control mode |
| Ruralz Control streams | About 5,000 per replica (hypothesis) | `Reconnect` with `shed` | ceil(N / 5,000) + 1 replicas (hypothesis) |
| Node-count lag | Plus 10% per minute (target) | Over-admission after scale-out, 20 × `requests` fail-open (hypothesis) | Declared ceilings |

At 5,000 State Store calls per second per Node (hypothesis), the 800,000-call ceiling binds at 160 Nodes, before the Node ceiling; [Capacity planning](../operations/03-capacity-planning.md) sizes Nodes and State Store shards from these limits.

## Pointers to related documents

- [Data plane](03-data-plane.md#bounded-resources): the connection, request, buffer and stream ceilings of every Node.
- [Capacity planning](../operations/03-capacity-planning.md): Node and State Store sizing from these limits.
- [Zero-downtime upgrades](../operations/02-zero-downtime-upgrades-and-hot-reload.md): the `SO_REUSEPORT` handover and Drain order.
- [High availability and disaster recovery](../operations/04-high-availability-and-disaster-recovery.md): runbooks and Region failover; [Deployment topologies](../operations/01-deployment-topologies.md): Cell layouts.

## Open questions

| ID | Question | Options | Owner | Blocking? |
|---|---|---|---|---|
| OQ-scalability-and-distributed-state-1 | Should GCRA move to leased allowances? | (a) Per request (current); (b) leases for keys over a shard threshold, Planned (M4); (c) leases for all keys | scalability-and-distributed-state | No |
| OQ-scalability-and-distributed-state-4 | Should queue classes and State client bounds be configurable? | (a) Fixed (current); (b) Gateway `limits` fields; (c) `RURALZ_*` settings | configuration-model | No |
| OQ-scalability-and-distributed-state-5 | How does a Consumer get one exact global Quota across Regions? | (a) Divided Environments or home Regions (current); (b) home-Region leases, Planned (M4); (c) CRDT counters | scalability-and-distributed-state | No |
| OQ-scalability-and-distributed-state-6 | Should Nodes cap HTTP/2 connection age to rebalance behind L4? | (a) No (current); (b) GOAWAY after 10 minutes with jitter (target); (c) a listener field | data-plane | No |
| OQ-scalability-and-distributed-state-7 | How does a Cluster add capacity during a long Ruralz Control outage? | (a) 30% headroom (target); (b) OCI seeding (OQ-system-overview-12); (c) Last-Known-Good in images; any with `${RURALZ_DATA_DIR}` persistent where Nodes may be rescheduled (current) | high-availability-and-disaster-recovery | No |
| OQ-scalability-and-distributed-state-8 | Should Ruralz offer built-in session affinity or a session store? | (a) No: `ring-hash` and Plugins (current); (b) cookie affinity; (c) a session Policy type | traffic-management-and-resilience | No |
| OQ-scalability-and-distributed-state-9 | Can Nodes detect a Cluster resolving different State Stores? | (a) Operator discipline (current); (b) a State Store identity in heartbeats, flagged as Drift | control-plane-and-gitops | No |
| OQ-scalability-and-distributed-state-12 | How are State Store failover and lost Cells reported (OQ-observability-18)? | (a) State Store monitoring (current); (b) Nodes report replication-offset jumps; (c) Ruralz Control aggregates Cell health | observability | No |
| OQ-scalability-and-distributed-state-13 | Must the State Store holding Quota and Token Budget counters persist? | (a) SHOULD for windows over one day (current); (b) MUST, checked at startup; (c) operator choice | scalability-and-distributed-state | No |
| OQ-scalability-and-distributed-state-16 | Should counters follow clients evacuated to another Cell? | (a) No: one extra limit per open window (current); (b) an export and import tool; (c) Region-pinned tenants only for spend-bearing Quotas | scalability-and-distributed-state | No |
