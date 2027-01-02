# Capacity Planning

## Summary

This document turns workload figures into Node counts, container sizes, State Store shards and Ruralz Control replicas, with its own coefficients, three worked examples, headroom, autoscaling bounds, costs and re-planning triggers. Every coefficient carries a (target) or (hypothesis) tag (P10). Its readers are operators sizing a Cell and architects checking Cell ceilings.

## Scope and non-goals

In scope: sizing Ruralz Gateway Nodes, each Cell's State Store, Ruralz Control replicas and the Control Store in one Region; Planned (M4: Multi-region) multi-region pre-provisioning applies it per Region. "Pack 8.x" cites the [foundation pack](../_meta/foundation-pack.md).

Non-goals, with owners:

- Per-Node limits and caps: [Data plane](../architecture/03-data-plane.md#bounded-resources), [Scalability](../architecture/11-scalability-and-distributed-state.md#per-node-limits) and the other documents that own them, which win on conflict.
- Ceilings, accuracy bounds and autoscaling signals: [Scalability and distributed state](../architecture/11-scalability-and-distributed-state.md).
- Topologies and starting sizes: [Deployment topologies](01-deployment-topologies.md), whose [Sizing defaults](01-deployment-topologies.md#sizing-defaults) this model replaces.
- Rollout pacing and Control Store internals: [Control plane and GitOps](../architecture/04-control-plane-and-gitops.md); upgrade order: [Release, versioning and compatibility](../engineering/04-release-versioning-and-compatibility.md).
- Failover runbooks: [HA and DR](04-high-availability-and-disaster-recovery.md). Prices: operators, in the [Cost template](#cost-template).

## Planning inputs

Collect one row per Route class: Routes sharing protocol, Filter Chain (`ruralz bundle render --effective --route`) and body shape. Measure the busiest 5 minutes (target) in 30 days, or forecast. Access-log records carry `route` where [Observability](../architecture/10-observability.md#metrics-catalog) series carry only `listener` (OQ-capacity-planning-8).

| Input | Symbol | Source |
|---|---|---|
| Peak rate per Route class | λ_r | `ruralz_http_requests_total` by `route`, or a forecast |
| Closest workload class | c_base | Plain HTTP/1.1 proxying; HTTP/1.1 with `auth.jwt` and `ratelimit`; the same over HTTP/2 and TLS 1.3; gRPC unary (K-1) |
| Upstream legs; parallel steps | k_r; q_r | The Route's `composition` steps |
| Merged body; AI prompt size (KiB) | β_r; e_r | Access-log `response_bytes`, `request_bytes` by `route` |
| Plugin Phase calls per request | p_r | `Plugin.spec.phases` of attached `plugin` Policies |
| Mean duration with Upstream; session lifetime | W_r; L | `ruralz_http_request_duration_seconds` (unary); access-log `duration` |
| Client connections, a QUIC connection counted as the 40 connection slots it takes; new TLS and QUIC connections per second | C; λ_hs | `ruralz_listener_open_connections`, its `protocol="http3"` series times 40; `ruralz_listener_connections_total` |
| Stream opens per second; streams; subscribed streams | λ_open; S; S_sub | `ruralz_http_requests_total` of streaming Routes; S = λ_open × L; S_sub on chains with `onChunk`, and multiplexed WebSocket sessions |
| Chunks or messages per stream per second | r_chunk | `ruralz_ai_time_per_output_chunk_seconds` or message rate |
| State Store calls: blocking, post-commit, per open | s_r; w_r; s_open | [State Store sizing](#state-store-sizing); `ruralz_state_calls_total` by `op` checks them |
| Calls of the hottest key; hash slot | λ_key; λ_slot | min(offered, 2 × `requests`) per second of the busiest `config.key` ([hot keys](../architecture/11-scalability-and-distributed-state.md#distributed-rate-limits)) |
| Keys; cache entries and mean size | K_rl, K_q; E_c, b_c | Cardinality of `config.key`, Consumers and Quotas; K_q counts the requests under way that hold a Token Budget too |
| Upstream attempts per second; duration; pooled connections | λ_u; W_u; C_up | Σ λ_r × legs; `ruralz_upstream_attempt_duration_seconds`; `ruralz_upstream_pool_connections` |
| Routes; snapshot size | R; s_snap | `ruralz bundle build`; K-18 |
| L4 connection cap per Node, a UDP flow counted as 40; client reconnect window | C_cap; W_rc | Balancer setting; client jitter, a (hypothesis) for the client owner |
| Zones; Regions | Z; R_g | Topology |
| Nodes planned, at maxReplicas, serving; largest Rollout batch | N; N_max; N_serving; n_batch | This model; autoscaler; `ruralz_control_cluster_nodes`; [Rollout plan](../architecture/04-control-plane-and-gitops.md#rollout-plan-batches-and-gates): N under `all-at-once`, half the non-canary Nodes under `canary` (target) |
| Nodes of one Ruralz Control deployment | N_all | Σ `ruralz_control_connected_nodes` over replicas and Clusters |
| Environments; Revision, diff and source sizes | E; s_rev, s_diff, s_src | Ruralz Control; s_diff ≈ 0.1 × s_rev, s_src ≈ s_rev (hypothesis) |
| Revisions kept per Environment; older referenced ones | n_keep; n_ref | 50 (target), a [Control plane](../architecture/04-control-plane-and-gitops.md#build-and-revision-retention) policy; older referenced ones (active, Last-Known-Good, promoted), measured per deployment, 3 until measured (hypothesis) |
| Audit per day and days kept; Raft log; backups kept | d_audit; L_raft; n_bk | 10 MiB, 1 GiB, 14 until measured (hypothesis); days kept is the [audit retention](../architecture/04-control-plane-and-gitops.md#audit-and-security), the integer `audit.retentionDays` of Ruralz Control's process configuration, 365 by default (target) and applied on reload, a segment past it pruned only once a backup holds it |
| Growth and outage headroom | h | 30% (target), [Ruralz Control availability](../architecture/11-scalability-and-distributed-state.md#ruralz-control-availability) |

## Capacity model

The model sizes each Cell independently: a Cluster's Nodes use only their Cell's State Store ([Cells](../architecture/11-scalability-and-distributed-state.md#cells-and-blast-radius)) and no request crosses a Region to reach one (pack 8.13). Node count follows whichever binds first: CPU, connections, in-flight units or buffered bytes; memory follows the flood case.

*Figure 1: the capacity model from workload inputs to Node, State Store and Ruralz Control sizing.*

```mermaid
flowchart LR
    wl["Workload inputs: rate, legs, bodies per Route class"]
    st["Connections, streams, chunk and message rates"]
    ssin["State Store calls per request, keys, hot keys"]
    fl["Deployment inputs: Nodes, Environments, Revision size"]
    coef["Coefficients: this document and design owners"]
    cpu["CPU demand U"]
    units["Connections, in-flight units, buffered bytes"]
    hr["Headroom: zone fraction, h = 30% (target)"]
    nodes["Node count N, rounded to zones"]
    upst["Upstream maxConnections"]
    mem["Memory: M_node, flood floor, GOMEMLIMIT, container"]
    storm["Reconnect storms and W_rc"]
    ops["State Store operations O"]
    shards["Shards, replicas, maxmemory, client limit"]
    cell{"Within Cell ceilings?"}
    split["Split the Cell, pinning Consumers"]
    rc["Ruralz Control replicas and Control Store disk"]
    auto["Autoscaler minimum and maximum"]
    cost["Cost template"]
    wl --> cpu
    st --> cpu
    st --> units
    coef --> cpu
    coef --> units
    coef --> ops
    cpu --> hr
    units --> hr
    hr --> nodes
    nodes --> upst
    nodes --> mem
    upst --> mem
    nodes --> storm
    storm --> ops
    ssin --> ops
    wl --> ops
    ops --> shards
    nodes --> cell
    shards --> cell
    cell -- "no" --> split
    cell -- "yes" --> auto
    nodes --> rc
    fl --> rc
    auto --> cost
    mem --> cost
    rc --> cost
```

### Coefficients

Each coefficient is this document's own (target) or (hypothesis), or a value its Owner fixes; configuration defaults cite their owner, and retention counts are policies in [Planning inputs](#planning-inputs). CPU coefficients count microseconds of one dedicated core (hypothesis), so a Node on other hardware shows its difference through the CPU above plan trigger ([Re-planning triggers](#re-planning-triggers)).

| ID | Coefficient | Value | Owner |
|---|---|---|---|
| K-1 | c_base, CPU per request: plain HTTP/1.1 proxying of a 1 KiB response; HTTP/1.1 with `auth.jwt` and `ratelimit` on the `memory` driver; the same over HTTP/2 and TLS 1.3; gRPC unary with a 1 KiB message; Δ_redis, per blocking `redis` call | 80, 125, 142, 133 µs; 20 µs (target) | This document |
| K-2 | c_leg, per extra upstream leg; c_merge, per KiB merged | 14 µs; 30 µs (hypothesis) | This document |
| K-3 | c_plg, per Plugin Phase call; c_chunk, per chunk or message | 30 µs; 12 µs (target) | This document |
| K-4 | c_est, per prompt KiB estimated; c_hs, per TLS 1.3 handshake | 25 µs; 500 µs (hypothesis) | This document |
| K-5 | M_fix: loaded RSS, `maxBufferedBytes`, state tables; m_route per Route | 256 + 512 + 490 = 1,258 MiB; 2 KB (target) | This document; `maxBufferedBytes`: [Configuration model](../architecture/02-configuration-model.md#body-buffering-and-limits); state tables: [Per-Node limits](../architecture/11-scalability-and-distributed-state.md#per-node-limits) |
| K-6 | m_tls, TLS connection or WebSocket session; m_clear, cleartext or upstream connection | 96 KiB; 24 KiB (target) | This document |
| K-7 | m_unit, one in-flight unit: a request, a step, or a stream or session with both its directions | 64 KiB plus headers (hypothesis) | [Data plane](../architecture/03-data-plane.md#streaming) |
| K-8 | Flood: m_c per connection; m_u per unit at a 256 KiB header block | 592 KiB; 320 KiB (hypothesis) | [Data plane](../architecture/03-data-plane.md#bounded-resources) |
| K-9 | C_max; I_max; n_str per HTTP/2 connection; M_rej, 2,000 pre-routing writes of 256 KiB | 20,000; 20,000; 250; 500 MiB (target) | Data plane |
| K-10 | m_share, 32 KiB per subscribed stream, and per WebSocket session or connection in [multiplexer mode](../architecture/07-multi-protocol.md#multiplexing), from a 128 MiB share. With `compression` such a connection takes 64 KiB, and a session 64 KiB more for each direction while a compressed message comes ([Messages and frames](../architecture/07-multi-protocol.md#messages-and-frames)) | About 4,000 streams (hypothesis) | Data plane |
| K-11 | u_s, units per stream or WebSocket session, plus one per running GraphQL operation of a session; a_ll, the share of I_max that long-lived operations may hold | 1; 0.5, the default of `limits.maxLongLivedPercent` (target) | [Data plane](../architecture/03-data-plane.md#bounded-resources) |
| K-12 | q_shard, GCRA calls per shard at 70% script CPU | About 100,000 per second (hypothesis) | [Cell sizing](../architecture/11-scalability-and-distributed-state.md#cell-sizing) |
| K-13 | State Store connections per shard per Node | 2 plus 8 (target) | Scalability |
| K-14 | m_key, bytes per limit or Quota key; calls per Node for an unknown mix | 128 B; 5,000 per second (hypothesis) | This document; [Sizing defaults](01-deployment-topologies.md#sizing-defaults) |
| K-15 | Control Streams; Snapshots per second, per replica | 5,000; 20 (hypothesis) | [Control plane](../architecture/04-control-plane-and-gitops.md#heartbeat-and-backpressure) |
| K-16 | Heartbeat interval, a configuration default | 15 s (target) | Control plane |
| K-17 | Largest batch at 10,000 Nodes | 5 minutes (target) | Control plane |
| K-18 | K retired snapshots; grace; snapshot heap per Route | 2; 30 s; 0.5 KB (target) | [Data plane](../architecture/03-data-plane.md#configuration-snapshots-and-hot-reload) for K and the grace period; this document for the heap |
| K-19 | s_rev per resource; replica container; Enrollments per second per leader | About 1.5 KiB; 2 vCPU, 4 GiB; about 20 (hypothesis) | This document; Sizing defaults; [RA-3](01-deployment-topologies.md#ra-3-multi-region-active-active-with-cells) |
| K-20 | e, prompt estimate error (SM-10) | 2% (hypothesis) | [Vision](../vision/01-vision-and-positioning.md#success-metrics), with `tokenEstimate` ratios that `ruralz ai calibrate` measured |
| K-21 | P_plg, `limits.maxPluginMemoryBytes` default | 2 GiB (target) | WASM plugin system |
| K-22 | `GOMEMLIMIT` share of container; `maxmemory` use; shard GCRA share | 0.9; 0.7; 0.5 (target) | [Scale unit](../architecture/11-scalability-and-distributed-state.md#scale-unit) for 0.9; Cell sizing for 0.7 and 0.5 |
| K-23 | Kernel memory: m_ks, a connection whose peer takes nothing; m_kc, a client that sends what nobody reads; m_kr, a response from an HTTP/1.1 Upstream that its client does not take | 200 KiB; 512 KiB; 512 KiB (hypothesis) | [Data plane](../architecture/03-data-plane.md#bounded-resources) |

### Formulas

```text
CPU per Node class (vCPU): V vCPU per Node, Z zones, h headroom
  c_r    = c_base + Δ_redis × s_r + (k_r − 1) × c_leg + β_r × c_merge + p_r × c_plg + e_r × c_est
  U      = Σ_r λ_r × c_r  +  S × r_chunk × c_chunk  +  λ_hs × c_hs
  u_z    = 0.8 × (Z − 1) / Z            CPU fraction per Node; 0.53 at Z = 3            (target)
  N_cpu  = ceil((1 + h) × U / (V × u_z))

Ceilings: C_max, I_max (K-9), long-lived share a_ll (K-11), maxBufferedBytes, stream share (K-10)
  f_z    = min(0.5, u_z)                ceiling fraction; 0.4 at Z = 2, 0.5 at Z ≥ 3    (target)
  I      = Σ_r λ_r × W_r × (1 + q_r)  +  S × u_s
  B      = Σ_r λ_r × W_r × b_r  +  S_sub × m_share          b_r: bytes a request reserves at once
  N_conn = ceil((1 + h) × C / (f_z × C_max))
  N_unit = ceil((1 + h) × max(I, S × u_s / a_ll) / (f_z × I_max))
  N_buf  = ceil((1 + h) × B / (f_z × maxBufferedBytes)), and S_sub within f_z of K-10
  N      = round up to a multiple of Z ( max(3, N_cpu, N_conn, N_unit, N_buf) )            (target)
  N_s    = N × (Z − 1) / Z              survivors of a zone loss

Upstreams: per Upstream u and survivor Node
  λ_u,node = (1 + h) × λ_u / N_s        attempts per second
  A_u      = (1 + h) × λ_u × W_u / N_s  attempts in flight; a stream or WebSocket leg holds one for life,
           and a WebSocket connection that clients share one for all their sessions
  maxConnections_u ≥ max(λ_u,node, A_u) (target), with at least three Endpoints,
           since one Endpoint holds at most 50% of maxConnections                       (target)

Memory per Node
  m_conn = m_tls on `https` listeners, m_clear on `http`; m_up = m_tls or m_clear by Upstream TLS
  P_plg  = K-21 when a Route attaches a `plugin` Policy, else 0
  G_geo  = 2 × the `RURALZ_GEOIP_DATABASE_FILE` file size when set, else 0: the GeoIP database
           in use and a new file loading                                                (hypothesis)
  M_node  = M_fix + m_route × R + P_plg + G_geo + (1 + h) × (C × m_conn + I × m_unit + C_up × m_up) / N_s
            conservative, as M_fix reserves the full maxBufferedBytes and state tables
  M_flood = M_fix + m_route × R + P_plg + G_geo + (K + 2) × s_snap + M_rej + C_cap × m_c
            + min(I_max, C_cap × n_str) × m_u + min(I_max, Σ_u maxConnections_u) × m_up  (hypothesis)
  C_cap   ≥ planned connections per survivor / 0.8                                      (target)
  GOMEMLIMIT ≥ max(M_node, M_flood);  container = GOMEMLIMIT / 0.9                       (target)

State Store per Cell
  O       = Σ_r λ_r × (s_r + w_r)  +  λ_open × s_open
  n_shard = max(ceil((1 + h) × O / (0.5 × q_shard)), ceil(N_max × λ_node × s / (0.5 × q_shard)))  (hypothesis)
            at most 16 shards (target), else split the Cell
  λ_node  = one Node's steady rate at its scale-out threshold, per workload class:
            request-bound: V × u_z / c_r requests per second                          (target)
            connection- or stream-bound: threshold sessions / L opens per second,
            f_z × a_ll × I_max / (u_s × L) when the long-lived share binds            (target)
            burst upgrades and opens are checked only by the W_rc,min rule below
  λ_key × (1 + h) ≤ 0.25 × q_shard;  λ_slot × (1 + h) ≤ 0.5 × q_shard                    (hypothesis)
  maxmemory per shard ≥ ((K_rl + K_q) × m_key + E_c × (b_c + m_key)) / n_shard / 0.7     (target)
  maxclients ≥ 10 × N_max               2 plus 8 connections per shard per Node (K-13)   (target)

Reconnect storms: c_up and s_up are the CPU and State Store calls of one upgrade or open
  S_pinned = sessions older than the activation two back: S × e^(−2 × T_act / L)       (hypothesis)
             for activations T_act apart and exponential lifetimes, nearing S as they bunch;
             plan S unless activations stay 1.5 × L apart                              (hypothesis)
  λ_storm  = S_pinned × n_batch / N / W_rc       snapshot retirement
           = (S / Z) / W_rc                      zone loss or a zone's Drain
  λ_storm × (c_hs + c_up) ≤ 10% of survivor CPU, and survivor CPU plus storm ≤ 80%      (target)
  (1 + h) × λ_storm × s_up ≤ 0.5 × q_shard × n_shard                                     (hypothesis)
  W_rc,min = S_pinned × n_batch / N × max((c_hs + c_up) / (0.1 × V × N),                (target)
             (1 + h) × s_up / (0.5 × q_shard × n_shard))                                 (hypothesis)

Ruralz Control deployment
  r_min    = smallest r with r − ceil(r / Z) ≥ N_all / (0.8 × 5,000 streams (K-15))     (hypothesis)
  replicas = voters = 3 when r_min ≤ 3, else 5 (target): 3 up to 8,000 Nodes,
             5 up to the 10,000-Node deployment ceiling at Z = 3                        (hypothesis)
  heartbeats per second = N_all / K-16 interval
  T_batch  ≈ n_batch / (replicas × K-15 Snapshots per second), when a Delta does not fit
  D_store  = E × (n_keep + n_ref) × (s_rev + s_diff + s_src) + d_audit × days kept
             + L_raft + two Raft snapshots + s_relay + s_pin
  s_relay  = the Plugin artifacts and signature referrers retained Revisions reference,
             each digest once, and s_pin: the Plugin pull relay cache under
             ${RURALZ_DATA_DIR}
  s_pin    = the files retained Revisions pin by digest, each digest once, in the
             content store
  s_git    = 256 MiB per tracked Git branch, twice that while one is fetched:
             ${RURALZ_DATA_DIR}/git, on every replica that led                         (target)
  days kept = audit.retentionDays, 365 by default (target); a segment past it is pruned
             only once a backup holds it, so while backups fail the audit grows d_audit per day:
             days to 70% = (0.7 × volume − D_store − s_git) / d_audit
  volume   ≥ (D_store + s_git) / 0.7                                                    (target)
```

b_r counts each body that the Node reads whole and what it builds from it, each in whole 32 KiB (target) increments: a typical JSON body takes 5.6 to 7.4 times its length (target) while a Policy reads it, and more for a Policy that rewrites it or has OPA or Cedar decide on it ([Body buffering and limits](../architecture/02-configuration-model.md#body-buffering-and-limits)). `maxBufferedBytes` bounds what is live. The garbage of bodies comes on top of it, up to as much again before the collector runs, unless `GOMEMLIMIT` makes it run earlier; M_node has no room for garbage of its own, so every Node that reads bodies whole needs this limit.

Where `GOMEMLIMIT` is unset or empty, `ruralzd` sets the limit, and so does `ruralz-control`. At start each reads the memory limit of its cgroup and of those above it, of cgroup version 1 or 2, gives the Go runtime 90% of the lowest (target) and logs the value. A container with a memory limit thus needs no `GOMEMLIMIT`. Set it where no cgroup limits the process, and for a Node on a VM with in-place upgrades, where a cgroup limit has room for two processes ([Headroom and failure capacity](#headroom-and-failure-capacity)). `GOMEMLIMIT=off` leaves the runtime without a limit. A cgroup limit that changes while the process runs takes effect when it starts again.

Every `https` listener negotiates HTTP/2 by ALPN and every `http` listener accepts h2c ([Listeners](../architecture/03-data-plane.md#listeners-and-protocols)), so 80 connections can hold all 20,000 units (target): an L4 connection cap alone does not bound memory, and M_flood charges I_max × m_u, 6,250 MiB (hypothesis), on every Node until OQ-capacity-planning-5 closes. `ruralz_http_active_requests` counts requests and sessions, not parallel steps or the GraphQL operations of a session, undercounting units by (1 + q_r) on composition Routes and by u_s on such sessions.

A call to a `grpc` Upstream takes up to 64 KiB more than m_unit and m_u say, for what comes of its messages before the Node asks for it and for what waits to go out (hypothesis) ([Memory of messages](../architecture/07-multi-protocol.md#memory-of-messages)). M_flood grows by 1,250 MiB where every unit is such a call (hypothesis).

A response over HTTP/2 or HTTP/3 whose client does not take it holds up to 256 KiB more than m_unit and m_u say, and an HTTP/2 connection to an Upstream up to 64 KiB more than m_up for the frames that it reads (target) ([Bounded resources](../architecture/03-data-plane.md#bounded-resources)). M_flood grows by 5,000 MiB where every unit is such a response, and by 1,250 MiB more where each has a connection of its own (hypothesis).

A Node whose Routes serve GraphQL adds up to 32 MiB to M_fix for the documents that its clients register, and with a supergraph as much again for its plans (target) ([Bounded resources](../architecture/03-data-plane.md#bounded-resources)).

A QUIC connection is 40 connections of this model: it takes 40 slots of C_max, and its worst case is 40 × m_c, what its client has not acknowledged of the responses included (hypothesis). Unread request data may take 3 MiB more, so M_flood grows by 1,500 MiB where all 20,000 slots are 500 QUIC connections (target) ([Bounded resources](../architecture/03-data-plane.md#bounded-resources)). For planned traffic M_node holds: the 40 × m_tls it charges per QUIC connection, 3.75 MiB, leaves room for it (hypothesis).

### Kernel memory

What the kernel holds for the connections of a Node counts in the memory of its container, and neither `GOMEMLIMIT` nor `maxBufferedBytes` knows of it. While both sides of an exchange keep up, that is only what is on its way. For a side that does not, the Node bounds it on Linux ([Bounded resources](../architecture/03-data-plane.md#bounded-resources)):

| What the kernel holds | Memory of each connection |
|---|---|
| What the Node wrote to a client or an Upstream that takes nothing | m_ks, 200 KiB (hypothesis): the 128 KiB that wait to be sent, the last write and what packets need besides their data |
| What a client sent and nobody has read: a body that the Upstream does not take, or bytes behind an HTTP/1.1 request that the Node answers | m_kc, 512 KiB, or 416 KiB where `net.core.rmem_max` is 208 KiB (hypothesis) |
| A response from an HTTP/1.1 Upstream that waits for its client | m_kr, as much as m_kc (hypothesis) |
| What was on its way to a peer that took a large message and went silent | About the maximum of `net.ipv4.tcp_wmem`, 4 MiB by default, for about 100 s, or until the Route `timeout` where that is later (hypothesis) |

A client that takes nothing of a large response from an HTTP/1.1 Upstream thus holds about 0.7 MiB, m_ks and m_kr together, and 1.2 MiB if it goes on sending (hypothesis). The tenth of the container that K-22 leaves beside `GOMEMLIMIT` has room for about 145 of the first or 85 of the second in each GiB of the container (hypothesis). A flood in which every unit is such a response and every client goes on sending needs C_cap × (m_ks + m_kc) + min(I_max, Σ_u maxConnections_u) × m_kr besides `GOMEMLIMIT`: 695 MiB for every 1,000 client connections and 10,000 MiB for 20,000 responses (hypothesis). Where the container has no room for that, a lower `circuitBreaker.maxConnections` of the HTTP/1.1 Upstreams bounds it.

Two settings hold the kernel's own bounds, each a minimum, a default and a maximum in bytes ([source](https://www.kernel.org/doc/html/latest/networking/ip-sysctl.html)):

- The maximum of `net.ipv4.tcp_wmem` bounds what the kernel holds of what a Node sent on one connection. A lower one also slows a large response to a client far away.
- The maximum of `net.ipv4.tcp_rmem` bounds what the kernel holds of what came on a connection for which the Node sets no bound of its own, such as one to an HTTP/2 Upstream or to the State Store. The Node reads those at once, so little waits there. It is 6 MiB by default before Linux 6.18 and 32 MiB since (hypothesis). A lower one also slows large responses from an HTTP/2 Upstream far away.

Both belong to the network namespace, so a Pod sets them for itself in `securityContext.sysctls`, which the Helm chart takes for the Nodes from `nodes.sysctls` ([Chart values](01-deployment-topologies.md#chart-values)). From Kubernetes 1.32 on, with Linux 4.15 or newer, it needs no allowance of the kubelet for them; older versions need `--allowed-unsafe-sysctls`, and a Pod with host networking cannot set them ([source](https://kubernetes.io/docs/tasks/administer-cluster/sysctl-cluster/)). On a VM they belong in a file under `/etc/sysctl.d/`.

These chart values bound what the kernel holds of what a Node sent on one connection to 1 MiB (target), with the minimum and the default that Linux has:

```yaml
nodes:
  sysctls:
    - name: net.ipv4.tcp_wmem
      value: "4096 16384 1048576"
```

## Worked examples

Every figure below is a (target) for a three-zone Cell (Z = 3, u_z = 0.53, f_z = 0.5), h = 30% (target). [H] marks lines resting on a (hypothesis) coefficient.

### Example 1: REST aggregation at 20k rps (target)

A partner API aggregates three Upstreams over HTTP/2 and TLS at 20,000 rps (target), with `auth.jwt` and a `redis` `ratelimit`.

| Input | Value |
|---|---|
| Route shape | `composition.mode: aggregate`, k = 3, q = 3 parallel steps (target) |
| Bodies | 1 KiB per step, 3 KiB merged; b = 192 KiB, six increments (target) [H] |
| Mean duration W | 40 ms, the slowest leg (target) |
| Connections; new TLS per second | 12,000 HTTP/2; 200 (target) |
| Upstreams | Three, cleartext HTTP/1.1, Endpoints in every zone (target) |
| State Store | s = 1 GCRA, w = 0; 50,000 keys; hottest key 5% of traffic (target) |
| Routes; Plugins | R = 500; none (target) |

```text
c_r      = 142 + 20 + 2 × 14 + 3 × 30 = 280 µs                                       (target) [H]
U        = 20,000 × 280 µs + 200 × 500 µs = 5.7 vCPU                                 (target) [H]
N_cpu    = ceil(1.3 × 5.7 / (4 × 0.53)) = 4; N_conn = ceil(1.3 × 12,000 / 10,000) = 2  (target)
I        = 20,000 × 0.04 × 4 = 3,200, N_unit = 1; B = 150 MiB, N_buf = 1             (target)
N        = max(3, 4, 2, 1, 1) = 4, rounded to 6 Nodes of 4 vCPU; N_s = 4             (target)
Upstream λ_u,node = 1.3 × 20,000 / 4 = 6,500 per second; A_u = 6,500 × 0.04 = 260     (target)
C_up     = 60,000 legs per second × 0.04 s = 2,400 pooled connections in use       (target)
M_node   = 1,258 + 1 + (1.3 × 12,000 × 96 KiB + 1.3 × 3,200 × 64 KiB                (target)
           + 1.3 × 2,400 × 24 KiB) / 4 = 1,708 MiB                                    (target)
C_cap    = 3,900 connections per survivor / 0.8 = 4,875                              (target)
M_flood  = 1,258 + 1 + 1 + 500 + 4,875 × 592 KiB + 20,000 × 320 KiB + 20,000 × 24 KiB  (target) [H]
         = 1,260 + 500 + 2,818 + 6,250 + 469 = 11,297 MiB                             (target) [H]
container = 11,297 / 0.9 = 12,552 MiB, so 13 GiB with GOMEMLIMIT 11,981 MiB           (target) [H]
O        = 20,000 GCRA per second, 26,000 with h: 1 shard; N_max = 12 at 7,619 rps  (target) [H]
           per Node needs ceil(12 × 7,619 / 50,000) = 2 shards                        (target) [H]
hottest key = 1.3 × 1,000 = 1,300 calls per second, under 25,000                      (target) [H]
```

| Result | Value |
|---|---|
| Nodes; container | 6 Nodes of 4 vCPU; 13 GiB, `GOMEMLIMIT` 11,981 MiB, L4 cap 4,875 (target) [H] |
| `circuitBreaker.maxConnections` per Upstream | 8,192, above 6,500 attempts per second (target) |
| State Store; Ruralz Control | 2 shards with replicas; 3 replicas (target) [H] |

| Headroom check | Survivors | Utilization |
|---|---|---|
| Zone loss at peak | 4 Nodes, 16 vCPU (target) | CPU 36%; 62% of C_cap (target) |
| Zone loss at peak plus 30% | 4 Nodes (target) | CPU 46%; 80% of C_cap (target) |
| Composite zone loss | 4,000 reconnects in 30 s, State Store failover, a replica lost (target) | CPU 47%; 15 s of fail-open Rate Limits (target) [H] |
| Ruralz Control outage at peak plus 30% | 6 Nodes, no scale-out (target) | CPU 31% (target) |

Merging dominates CPU, 90 of 280 µs (target) [H]; the flood floor sets memory. At 10x load (target), a key with 15% of traffic would send 39,000 calls per second (target) and need the Hot key rule.

### Example 2: AI with 500 concurrent streams (target)

An assistant streams completions over SSE and TLS from one `ai` Upstream, 500 streams (target), with `auth.jwt` and an `ai.token-budget` Policy, which subscribes `onChunk`. Its `AIModel` has one candidate, not a `gemini` one, and `limits.maxAttempts: 1`, so attempts = 1.

| Input | Value |
|---|---|
| Streams S = S_sub; new streams λ | 500; 25 per second over 20 s each (target) |
| Chunk rate | 100 per second (target) |
| Prompt; output cap C | 16 KiB, about 2,000 tokens; `max_tokens` 4,096 (target) |
| State Store | s = 1 reservation, w = 1 settlement; 2,000 Consumers with monthly token Quotas, none above 1% of streams (target) |

```text
c_admit  = 142 + 20 + 16 × 25 = 562 µs                                               (target) [H]
U        = 500 × 100 × 12 µs + 25 × 562 µs + 25 × 500 µs = 0.63 vCPU                 (target) [H]
N_cpu    = ceil(1.3 × 0.63 / 2.13) = 1; share ceil(1.3 × 500 / (0.5 × 4,000)) = 1     (target) [H]
N_unit   = ceil(1.3 × (500 × 1 / 0.5) / 10,000) = 1                                  (target)
N        = 3 Nodes of 4 vCPU, the high-availability minimum; N_s = 2                  (target)
Upstream A_u = 1.3 × 500 / 2 = 325 legs held; λ_u,node = 16 per second               (target)
m_stream = 96 KiB client + 96 KiB provider TLS + 32 KiB share + 80 KiB prompt = 304 KiB  (target) [H]
M_node   = 1,258 + 1.3 × 500 × 304 KiB / 2 = 1,355 MiB                               (target) [H]
C_cap    = 325 / 0.8, rounded up to 500 connections                                   (target)
M_flood  = 1,258 + 500 + 500 × 592 KiB + 20,000 × 320 KiB + 1,024 × 96 KiB             (target) [H]
         = 1,258 + 500 + 289 + 6,250 + 96 = 8,393 MiB                                 (target) [H]
container = 8,393 / 0.9 = 9,326 MiB, so 10 GiB with GOMEMLIMIT 9,216 MiB              (target) [H]
reserved  = 500 × (2,000 + 4,096) = 3,048,000 tokens in flight                        (target)
overshoot = 500 × 2,000 × e + (attempts − 1) × 3,048,000 + hidden reasoning above C  (target) [H]
          = 20,000 at e = 2%, 300,000 at e = 30%; attempts = 2 adds 3,048,000         (target) [H]
```

| Result | Value |
|---|---|
| Nodes; container | 3 Nodes of 4 vCPU; 10 GiB, L4 cap 500 (target) [H] |
| `circuitBreaker.maxConnections`; State Store | 1,024 default; 1 shard, a replica, persistence for the monthly window (target) |
| Overshoot bound | 20,000 tokens at 2% error, 300,000 at 30% (target), a (hypothesis) [bound](../architecture/11-scalability-and-distributed-state.md#consistency-and-accuracy-bounds) of [AI/LLM gateway](../architecture/06-ai-llm-gateway.md#settlement) |

| Headroom check | Survivors | Utilization |
|---|---|---|
| Zone loss at peak plus 30% | 2 Nodes, 325 streams each (target) | CPU 10%; share 8%; 65% of C_cap (target) [H] |
| Composite zone loss | Plus a State Store failover (target) | About 15 s of `RZ-STS` 503s, 375 refused admissions (target) [H] |

The Token Budget binds, not CPU: each Consumer's Quota MUST cover its concurrent reservations, 6,096 tokens per stream (target). As the `ai.token-budget` default is `closed` ([ADR-0014](../adr/0014-ai-api-surface.md)), this State Store needs automatic failover and MUST NOT hold `cache` or `ai.semantic-cache` entries, which go to a `stateStore.cache` deployment ([Distributed caches](../architecture/11-scalability-and-distributed-state.md#distributed-caches)). Spend alerts SHOULD use the 30% row until `ruralz ai calibrate` has measured the provider's `tokenEstimate`.

### Example 3: 200k WebSocket connections (target)

A notification service holds 200,000 (target) WebSocket sessions over TLS, with `auth.jwt` and a `ratelimit` on the upgrade and no `onChunk` Policy, so no stream share.

| Input | Value |
|---|---|
| Sessions C = S; u_s; a_ll | 200,000; 1; 0.5, the default share (target) |
| Rate-limit key | Per client; the hottest under 1% of upgrades (target) |
| Messages | 0.1 per second each way per session: 40,000 per second (target) |
| Lifetime L; Route `timeout` | 1 hour, 56 opens per second; `timeout: 4h` (target) |
| Upstream | `protocol: websocket`, cleartext, a connection per session, three Endpoints (target) |
| Reconnect window W_rc | 30 s of client jitter (target) [H] |

```text
per Node at f_z = min(0.5 × 20,000, 0.5 × 0.5 × 20,000 / 1) = 5,000 sessions          (target)
N_unit   = ceil(1.3 × (200,000 × 1 / 0.5) / 10,000) = 52; N_conn = 26                 (target)
N        = 52, rounded to 54 Nodes of 2 vCPU; N_s = 36                                (target)
U        = 40,000 × 12 µs + 56 × (142 + 20 + 500) µs = 0.52 vCPU                     (target) [H]
survivor = 1.3 × 200,000 / 36 = 7,222 sessions, one unit each                        (target)
M_node   = 1,258 + 7,222 × (96 + 24 + 68) KiB = 2,584 MiB, a session being its TLS   (target) [H]
           connection, its Upstream connection and one unit for both directions      (target) [H]
C_cap    = 7,222 / 0.8 = 9,028; maxConnections 9,028 for 7,222 legs held             (target)
M_flood  = 1,258 + 500 + 9,028 × 592 KiB + 20,000 × 320 KiB + 9,028 × 24 KiB           (target) [H]
         = 1,258 + 500 + 5,219 + 6,250 + 212 = 13,439 MiB                             (target) [H]
container = 13,439 / 0.9 = 14,932 MiB, so 15 GiB with GOMEMLIMIT 13,824 MiB           (target) [H]
retirement storm, all-at-once, S_pinned = 200,000: λ_storm = 200,000 / 30 s = 6,667 per second  (target) [H]
           CPU 6,667 × 662 µs = 4.4 vCPU, 4.1% of 108; GCRA 8,667 with h, 17% of 50,000  (target) [H]
W_rc,min = 200,000 × max(662 µs / 10.8 vCPU, 1.3 / 50,000) = max(12.3 s, 5.2 s) = 12.3 s  (target) [H]
           6.1 s under `strategy: canary`, whose largest batch holds half the Nodes     (target) [H]
zone-loss storm = 66,667 / 30 s = 2,222 per second, 1.5 vCPU of 72                    (target) [H]
λ_node   = f_z × a_ll × I_max / (u_s × L) = 5,000 / 3,600 s = 1.39 opens per second   (target)
           rule 2: floor(1 × 50,000 / (1.39 × 1)) = 35,971, above 1,000 per Cell and 72  (target) [H]
           n_shard second term: ceil(72 × 1.39 × 1 / 50,000) = 1 shard                 (target) [H]
timeout expiry after a mass reconnect: e^(−4) × 200,000 = 3,663 in 30 s, 122 per second  (target) [H]
           with the 1 h default, 73,576 in 30 s, 2,453 per second every hour            (target) [H]
```

| Result | Value |
|---|---|
| Nodes; container | 54 Nodes of 2 vCPU; 15 GiB, L4 cap 9,028 (target) [H] |
| `circuitBreaker.maxConnections` | 9,028 on a dedicated Upstream, kept after losing one of three Endpoints (target) ([Circuit breakers](../architecture/09-traffic-management-and-resilience.md#circuit-breakers)) |
| State Store | 56 GCRA calls per second, 6,667 in a storm: 1 shard with a replica (target) [H] |
| Sensitivity | A Cluster that serves only sessions can set `limits.maxLongLivedPercent: 100`: 27 Nodes of 2 vCPU and 21 GiB, with 14,444 sessions per survivor (target) [H] |

| Headroom check | Survivors | Utilization |
|---|---|---|
| Zone loss at peak | 36 Nodes, 5,556 sessions each (target) | Long-lived share 56%; 62% of C_cap (target) |
| Zone loss at peak plus 30% | 36 Nodes, 7,222 sessions each (target) | Long-lived share 72%; 80% of C_cap (target) |
| Composite zone loss | 2,222 handshakes per second, State Store failover, a replica lost (target) [H] | CPU 3.0%; upgrades fail open 15 s (target) [H] |
| Snapshot retirement, all-at-once | 200,000 sessions in W_rc = 30 s (target) [H] | CPU 4.1%; GCRA 17% of a shard's share (target) [H] |

When a third snapshot would be retired, streams pinned to the oldest end at once with 1001 ([Data plane](../architecture/03-data-plane.md#why-no-in-flight-request-is-dropped)); only client jitter spreads them, not the 30 s grace (target) (OQ-capacity-planning-7). Clients faster than W_rc,min need `strategy: canary`, shards or CPU. Activations 90 minutes apart, 1.5 × L (target), keep each retirement near 5% of sessions (hypothesis); the 4 h `timeout` stops hourly resynchronized expiry.

## Headroom and failure capacity

Capacity covers peak plus h on the survivors of the largest single failure. Failures compose only where the table says; every example checks the composite zone loss.

| Failure or event | Capacity rule | Formula or value | Owner of the bound |
|---|---|---|---|
| Node loss | At least three Nodes; clients retry | N ≥ 3 (target) | [Gateway availability](../architecture/11-scalability-and-distributed-state.md#ruralz-gateway-availability) |
| Zone loss | Survivors under 80% CPU, 80% of each ceiling and 80% of C_cap | u_z; f_z; C_cap (target) | [Autoscaling signals](../architecture/11-scalability-and-distributed-state.md#autoscaling-signals) |
| Composite zone loss | Plus a State Store primary and a Ruralz Control replica | Survivor CPU plus storm ≤ 80% (target); `failureMode` for about 15 s; N_all / (replicas − ceil(replicas / Z)) streams per replica (hypothesis) | This document |
| Header or stream flood | Memory holds every ceiling at once | `GOMEMLIMIT` ≥ M_flood (hypothesis), and the container the [kernel's part](#kernel-memory) besides | [Data plane](../architecture/03-data-plane.md#bounded-resources) |
| Ruralz Control outage or quorum loss | No Enrollment, so autoscaling adds nothing | h = 30% (target) | [Ruralz Control availability](../architecture/11-scalability-and-distributed-state.md#ruralz-control-availability) |
| Home Region loss, Planned (M4: Multi-region) | Active-active Cells across Regions, one per Region | Pre-provision R_g / (R_g − 1) × each Region's peak share (target) | [Topologies](../architecture/11-scalability-and-distributed-state.md#topologies) |
| State Store primary failover | A replica per shard across zones | Rate Limits fail open within N_serving × ceiling for about 15 s (hypothesis), pack 8.8 | [State Store availability](../architecture/11-scalability-and-distributed-state.md#state-store-availability) |
| Hot key | Above 25% of a shard: `config.localOnly`, a declared per-Node ceiling, a split `config.key` or its own Cell | λ_key × (1 + h) ≤ about 25,000; λ_slot × (1 + h) ≤ 50,000 per second (hypothesis) | [Rate limits](../architecture/11-scalability-and-distributed-state.md#distributed-rate-limits) |
| Reconnect storm (zone loss, Drain, snapshot retirement) | Handshakes and upgrade GCRA calls fit | λ_storm × (c_hs + c_up) ≤ 10% of survivor CPU (target); W_rc ≥ W_rc,min (hypothesis) | This document |
| Hot Reload under load | Configuration memory | (K + 2) × snapshot (target) | [Data plane](../architecture/03-data-plane.md#configuration-snapshots-and-hot-reload) |
| Zero-Downtime Upgrade on a VM | Two processes, each `GOMEMLIMIT` at M_flood ([ADR-0015](../adr/0015-zero-downtime-upgrades-so-reuseport.md)) | Host memory ≥ 2 × container (hypothesis): 26 GiB for Example 1 (target) | [Zero-downtime upgrades](02-zero-downtime-upgrades-and-hot-reload.md) |
| Ruralz Control replica or zone loss | Survivors at 80% of shedding onset | r_min (hypothesis) | [Scaling](../architecture/11-scalability-and-distributed-state.md#scaling-ruralz-control-and-the-state-store) |

During a handover the new process runs under 90% of the limit minus the old RSS (target), admitting each ceiling minus the old process's usage ([In-place handover](02-zero-downtime-upgrades-and-hot-reload.md#in-place-handover)). Independent limits below M_flood are not allowed: halving memory does not merely halve C_cap, as the 6,250 MiB (hypothesis) unit term is fixed, so a mid-Drain flood would OOM-kill a process.

```text
VM host memory during a handover
  planning:      host ≥ 2 × container                                            (hypothesis)
                 Example 1: 2 × 13 GiB = 26 GiB                                   (target) [H]
  independent split: 0.45 × host ≥ M_flood at C_cap', so
                 C_cap' = (0.45 × host − M_flood without the C_cap × m_c term) / m_c  (hypothesis)
                 Example 1 floor without connections: 1,260 + 500 + 6,250 + 469
                 = 8,479 MiB > 0.45 × 13,312 = 5,990 MiB even at C_cap' = 0         (target) [H]
                 Example 3: 1,258 + 500 + 6,250 + 212 = 8,220 MiB
                 > 0.45 × 15,360 = 6,912 MiB                                       (target) [H]
                 smallest Example 1 split host: 2 × 11,297 / 0.9 = 24.5 GiB, so
                 no split below the 26 GiB of planning                            (target) [H]
```

Zone-loss survivors run at up to 80% of saturation. Gateway-added p99 holds the 1 ms of SLO-GW-2 ([SLO definitions](../architecture/10-observability.md#slo-definitions)) at 60% of saturation (hypothesis) but can exceed it at 80% (hypothesis), so a zone loss burns SLO-GW-2; a Cluster that must hold 1 ms (target) through it plans with u_z = 0.6 × (Z − 1) / Z (target) (OQ-capacity-planning-6).

## Autoscaling policies

Autoscaling reacts inside the plan, never replacing it. On Kubernetes a HorizontalPodAutoscaler does it ([T4](01-deployment-topologies.md#t4-kubernetes-with-helm-hpa-and-crds)); VM groups follow the same rules. Thresholds use f_z and scale request gauges by units per request.

| Workload class | Binding resource | Signal at scale-out threshold | minReplicas | maxReplicas |
|---|---|---|---|---|
| Request-bound, Example 1 | CPU | Container CPU at u_z; `ruralz_http_active_requests` at f_z × 20,000 / (1 + q_r) = 2,500 (target) | N | 12, the shard bound (target) |
| Stream-bound, Example 2 | Stream share | `ruralz_node_buffered_bytes` at f_z × 128 MiB = 64 MiB (target) | max(3, N) | 6 (target) |
| Connection-bound, Example 3 | Long-lived share | `ruralz_listener_open_connections` or `ruralz_http_active_requests` at f_z × a_ll × 20,000 / u_s = 5,000 (target) | N, held static, as connections pin to Nodes | N plus one zone's share, 72 (target) |

Rules:

1. Scale out on the first signal over its threshold; scale in only when all are under half of it ([Autoscaling signals](../architecture/11-scalability-and-distributed-state.md#autoscaling-signals)).
2. maxReplicas MUST NOT exceed floor(n_shard × 0.5 × q_shard / (λ_node × s)) (hypothesis), with λ_node per workload class ([Formulas](#formulas)), or 1,000 per Cell (target), since autoscaling misses State Store saturation: 13 for Example 1, rounded to 12; 35,971 for Example 3 (target) [H].
3. Steps move at most one zone's share per stabilization period (target); balancers slow-start new Nodes over 30 to 60 s (target), as their tables and pools start cold ([Warm-up](../architecture/11-scalability-and-distributed-state.md#warm-up)).
4. In Control mode the published Node count rises at most 10% per minute after a 10-minute qualification (target) ([Replica roles](../architecture/04-control-plane-and-gitops.md#replica-roles)), so autoscaled Clusters SHOULD declare per-Node ceilings (pack 8.8, [ADR-0008](../adr/0008-rate-limiting-local-bucket-and-gcra.md); field `limits[].perNodeCeiling`).
5. Enrollment MUST keep up with the largest scale-out step per egress address (K-19).
6. Ruralz Control replicas and State Store shards are never autoscaled: adding a shard moves keys and a voter changes quorum ([ADR-0006](../adr/0006-control-store-raft-boltdb.md)).

## State Store sizing

The State Store is a Cell's only shared request-path dependency, so shards are sized from operations. Rate Limits pair a local token bucket with GCRA in one Lua `EVAL` ([ADR-0008](../adr/0008-rate-limiting-local-bucket-and-gcra.md)); local denials and over-limit cache hits cost no call.

| Policy type | Blocking calls before commit (s) | Post-commit writes (w) | Keys held |
|---|---|---|---|
| `ratelimit` | 1 GCRA per locally admitted request | None | One per key and `limits[]` entry |
| `quota` | 1 reservation script | At most 1 refund | One per Consumer Quota and window |
| `ai.token-budget` | 1 reservation | 1 settlement | One per Consumer Quota, or per key and `limits[]` entry, and window; one per request under way |
| `cache` (Response Cache) | 1 lookup, pipelined when independent | 1 store per cacheable miss | One per entry |
| `ai.semantic-cache` | 1 vector search, plus the declared embedding call | 1 store | Two per partition and two per principal; on valkey-search one more per entry |
| `plugin` with State Store Host Functions | 1 per Policy | 1 `onLog` write | Plugin-defined |

Consumptive calls whose keys share a hash tag run as one script (pack 8.7), so s can be below the Policy count; for an unknown mix, plan K-14.

| Example | O at peak | O with h | Shards and replicas | maxclients | maxmemory per shard |
|---|---|---|---|---|---|
| 1, REST aggregation | 20,000 per second (target) | 26,000 (target) | 2 primaries, 2 replicas (target) | Above 10 × 12 = 120 (target) | 1 GiB; keys need 9 MiB (target) [H] |
| 2, AI streams | 50 per second (target) | 65 (target) | 1 primary, 1 replica, persistence (target) | Above 10 × 6 = 60 (target) | 1 GiB; keys need 0.5 MiB (target) [H] |
| 3, WebSockets | 56; 6,667 in a storm at W_rc = 30 s (target) [H] | 73; 8,667 (target) [H] | 1 primary, 1 replica (target) | Above 10 × 72 = 720 (target) | 1 GiB (target) |

Sizing rules:

- GCRA runs at up to 50% of q_shard (hypothesis), leaving margin under 70% script CPU for a Node count lagging 40% (hypothesis): 16 shards (target) carry 800,000 calls per second, 615,000 at peak with h (hypothesis), matching [Cell sizing](../architecture/11-scalability-and-distributed-state.md#cell-sizing).
- A hot key cannot be split and hash tags gather a Consumer's keys, so λ_key and λ_slot are checked apart ([Hot key](#headroom-and-failure-capacity)).
- Memory stays under 70% of `maxmemory` (target) with `noeviction` wherever limit, Quota or Token Budget keys live. `maxclients` MUST exceed 10 × N_serving above 900 Nodes and SHOULD exceed 10 × N_max (target).
- Two of three zones reach a zonal primary at a 2 ms p99 (hypothesis); `stateStoreTimeout` stays at 5 to 10 ms (target).
- Persistence SHOULD be on where Quota or Token Budget windows exceed one day (OQ-scalability-and-distributed-state-13); cache entries never share a deployment with Token Budget keys: beside them, `cache` and `ai.semantic-cache` run only on a `stateStore.cache` deployment ([Distributed caches](../architecture/11-scalability-and-distributed-state.md#distributed-caches)).
- A Semantic Cache holds store rate × TTL × entry size bytes, up to 128 MiB per principal (target), and stores nothing above 70% of `maxmemory` (target). An entry takes about 1 KiB, 4 bytes per dimension and 4/3 of its completion, with valkey-search 1.2 almost twice that, and with the entry MAC key on Vector Sets 4/3 bytes more per dimension (hypothesis): 10 KB at 1,536 dimensions and a completion of 2 KiB ([Semantic Cache layout](../architecture/11-scalability-and-distributed-state.md#semantic-cache-layout)). Without a published Node count each Node stores at most 21 KB per 10 s for each GiB of `maxmemory` (hypothesis), so a small file-mode Cluster fills its cache slowly. On the `memory` driver it takes up to 64 MiB of each Node (target), which K-5 leaves out.
- A layout change adds no calls (pack 8.7). Only Quota counters on the switch-boundary path may admit up to twice the Consumer quota for one window per Node lacking the signal (hypothesis); GCRA and Token Budget counters admit nothing extra ([Layout changes](../engineering/04-release-versioning-and-compatibility.md#state-store-layout-changes)).
- Limits are exact only inside one Cell ([bounds](../architecture/11-scalability-and-distributed-state.md#consistency-and-accuracy-bounds)), so a Consumer reaching C_cells Cells gets up to C_cells × each limit (target), so a split pins each Consumer to one Cell by hostname or tenant, or divides limits with one Environment per Cell ([Divided](../architecture/11-scalability-and-distributed-state.md#regional-versus-global-quotas)).

## Ruralz Control sizing

Ruralz Control is off the request path, so its size follows Node count, Revision size and retention ([Formulas](#formulas)). Relay-served Nodes, Planned (M4: Multi-region), count toward N_all as in Sizing defaults: the replicas have the room for their streams when they lose their relays and come to the home Region as their [second address](../architecture/04-control-plane-and-gitops.md#a-second-address).

| Item, for 3 Environments, 1,200 Nodes and 5,000 Routes (target) | Value |
|---|---|
| Voters and replicas, one voter per zone | 3; 400 streams each, 600 after a zone or replica loss (target) |
| Heartbeats | 80 per second (target) |
| Encoded Revision s_rev | 5,751 resources × 1.5 KiB ≈ 8.4 MiB (target) [H] |
| Full resync after every replica restarts | 20 s; 504 MiB per second of egress across replicas (target) [H] |
| Control Store content, n_keep = 50 (target), n_ref = 3 | 159 Revisions × 17.6 MiB ≈ 2.7 GiB (target) [H] |
| Audit, Raft log, two Raft snapshots | 3.6 + 1 + 0.2 GiB (target) [H] |
| Plugin pull relay cache s_relay | The Plugin artifacts retained Revisions reference, each digest once; add it to D_store when Revisions carry Plugins (target) |
| Pinned files s_pin | The files retained Revisions [pin by digest](../architecture/02-configuration-model.md#content-pinned-by-digest), each digest once; it counts in D_store and again in s_relay when Revisions pin files (target) |
| Tracked Git branches s_git | 0.5 GiB for one branch while it is fetched (target) |
| Volume per replica | (D_store 7.5 GiB + s_git) / 0.7, so 20 GiB (target) [H] |
| Audit at the 365-day default retention (target) | Bounded at the 3.6 GiB above; while backups fail, pruning stops and 10 MiB per day fills 70% of the volume after about 614 days (target) [H] |
| Replica container | 2 vCPU, 4 GiB (target) [H]; the leader renders one Bundle for the Git source and two for requests at a time, and holds at most 192 MiB of pushed and edited files; each replica holds at most 64 MiB of the other request bodies that it forwards or that need no credential (target) ([Port limits](../architecture/04-control-plane-and-gitops.md#port-limits)) |
| Enrollment of a 90-Node step | 4.5 s (target) [H] |
| `${RURALZ_DATA_DIR}` per Node | 2 × (s_rev + s_src) = 34 MiB, and the artifact cache, within 1 GiB (target) [H] |

Every replica becomes a voter once it catches up after `ruralz control join` ([Control plane](../architecture/04-control-plane-and-gitops.md#certificates-and-replica-join)); a deployment serves at most 10,000 Nodes (target). In three zones, three voters keep zone-loss survivors at or below 4,000 streams, 80% of the shedding onset, up to 8,000 Nodes (hypothesis); five voters (target) keep 3,333 at 10,000 Nodes and quorum when the zone holding two fails, stricter than Scalability's ceil(N / 5,000) + 1, which leaves survivors at the onset. Each `ruralz control backup` of the Control Store ([ADR-0006](../adr/0006-control-store-raft-boltdb.md)) is about D_store; [HA and DR](04-high-availability-and-disaster-recovery.md) owns restores.

A [regional relay](../architecture/04-control-plane-and-gitops.md#the-regional-relay), Planned (M4: Multi-region), is sized for the streams of its Region, with r_min for N_region in place of N_all, and for two relays at least, so that one may be lost or replaced (hypothesis). Three parts differ from a replica:

- **Memory.** It holds the records of its Clusters, less than 1 KiB for each Node (hypothesis), and while a new state arrives the old one beside it.
- **Volume.** It holds s_relay, s_pin and one s_rev for each Revision that an Environment of its Clusters retains, without sources, diffs, audit log, Raft log and snapshots.
- **Between the Regions.** Each relay takes every Revision once, and sends the leader what its Nodes report. A revocation adds about 1.3 KB for each Node of its Cluster (hypothesis), since the Node's signed `Ack` and its certificate go along.

With the [Control Store in PostgreSQL](04-high-availability-and-disaster-recovery.md#a-control-store-in-postgresql), Planned (M4: Multi-region), two parts of this differ:

- **Database.** It holds D_store without s_relay, its log and snapshots included: the log is trimmed to 128 MiB (target), which stands for L_raft. The rows that autovacuum has yet to remove, the write-ahead log and the standbys come on top, as for any database that is written this much. The replicas open at most five connections each (target).
- **Replicas.** One of any number takes writes, so two survive the loss of one, and r_min alone asks for more. A replica's volume holds all content, as over Raft, but neither log nor snapshots.

## Cost template

Monthly cost is Σ quantity × operator-supplied unit price × hours.

| Line item | Quantity formula | Example 1 | Example 2 | Example 3 |
|---|---|---|---|---|
| Node vCPU | N × V | 24 (target) | 12 (target) | 108 (target) |
| Node memory | N × container | 78 GiB (target) [H] | 30 GiB (target) [H] | 810 GiB (target) [H] |
| `${RURALZ_DATA_DIR}` volumes | N × 1 GiB (hypothesis) | 6 GiB (target) | 3 GiB (target) | 54 GiB (target) |
| State Store servers | shards × 2, each `maxmemory` plus overhead | 4 of 1 GiB (target) | 2 of 1 GiB (target) | 2 of 1 GiB (target) |
| Ruralz Control replicas | replicas × (K-19 container, 20 GiB volume) | 3 (target) | 3 (target) | 3 (target) |
| L4 load balancer | Connections; new per second | 12,000; 200 (target) | 500; 25 (target) | 200,000; 56, 6,667 in a storm (target) [H] |
| Cross-zone traffic | Two thirds of State Store calls and Upstream legs or messages, without locality | 13,333 calls, 40,000 legs per second (target) | 33 calls per second (target) | 37 calls, 26,667 messages per second (target) |
| Access-log records | λ_r, `accessLog.when` unset | 20,000 per second (target) | 25 per second (target) | 56 per second (target) |
| Backups | n_bk × D_store | 105 GiB, shared (target) [H] | Shared | Shared |

Ruralz Control's cost divides across its Cells. No cost depends on a license or edition: every build has every feature (P1).

## Re-planning triggers

Each trigger is measured or a checkable event, and reruns the model for its Cell.

| Trigger | Metric | Threshold | Action |
|---|---|---|---|
| Traffic growth | `ruralz_http_requests_total` peak | Above 1.15 × planned λ (target) | Recompute N and n_shard |
| CPU above plan | Container CPU at peak | Above u_z on three days in seven (target) | Recompute c_r, then N |
| Gateway-added latency | `ruralz_http_gateway_duration_seconds` p99 | Above the 1 ms of SLO-GW-2 for 5 minutes (target) | Profile, then re-plan |
| Ceilings | `ruralz_listener_open_connections`, its `protocol="http3"` series times 40; `ruralz_http_active_requests` × units per request; `ruralz_node_buffered_bytes` | Above the autoscaling thresholds at peak (target) | Recompute N_conn, N_unit, N_buf |
| Overload | `RZ-RT-005` or `RZ-UP-006` in `ruralz_http_node_responses_total` | Any outside a declared incident (target) | Add Nodes or raise `maxConnections`, then re-plan |
| Memory | `ruralz_runtime_heap_bytes` | Above 70% of `GOMEMLIMIT` at peak (target) | Resize containers |
| Shard CPU | Script CPU; `ruralz_state_call_duration_seconds{op="gcra"}` by `zone` | Above 50% of a shard, or p99 above 1 ms for `zone="same"` or 2 ms for `zone="cross"` (hypothesis) | Add a shard or split the hot key |
| Shard skew | Calls per shard | Hottest above 1.5 × the mean (target) | Check λ_key and λ_slot |
| Shard memory | `used_memory` | Above 70% of `maxmemory` (target) | Resize or add a shard |
| Skipped or dropped work | `ruralz_state_calls_total` skipped; `ruralz_state_writes_dropped_total` | Above 0.1% of calls, or drops for 10 minutes (target) | Check shard latency |
| Snapshot retirement | `ruralz_config_activations_total`; `ruralz_snapshot_retirement_ended_total` | Activations under 1.5 × L apart with long streams, or any ended stream (target) | Recheck W_rc,min; use `strategy: canary` |
| Ruralz Control streams | Σ `ruralz_control_connected_nodes` / (replicas − ceil(replicas / Z)); shed reconnects | Above 4,000 (hypothesis), or any shed outside a restart | Move to five voters |
| Control Store volume | Volume use per replica | Above 70% (target) | Check `audit.retentionDays` and that backups succeed, since a segment is pruned only once a backup holds it, or resize |
| Rollout time | `ruralz_control_rollout_duration_seconds` p95 | Above 30 s at 100 Nodes (target) | Check Revision size and egress |
| Configuration size | Routes; `ruralz_config_activation_duration_seconds{stage="total"}` p99 | R crosses 1,000, 5,000 or 10,000, or reload above 1 s (target) | Recompute memory and reload |
| Cell ceilings | Nodes; shards | Above 800 Nodes or 12 shards per Cell (target) | Plan a split with Consumer pinning |
| Design change (event) | `ruralz bundle diff` against the active Revision; topology | New Policy type with a State Store call, protocol class, Region or zone count | Re-plan before shipping |

Operators SHOULD also rerun the model at each minor upgrade ([Release cadence](../engineering/04-release-versioning-and-compatibility.md#release-cadence-and-support-windows)).

## Open questions

| ID | Question | Options | Owner | Blocking? |
|---|---|---|---|---|
| OQ-capacity-planning-5 | Should small or connection-heavy Nodes get a lower in-flight unit or HTTP/2 stream ceiling, since an L4 cap leaves 6,250 MiB (hypothesis) of unit memory in every flood floor and blocks VM handover memory splits? | (a) Fixed 20,000 units and 250 streams (current); (b) Gateway `limits` fields, with OQ-deployment-topologies-21 and OQ-data-plane-1 | data-plane | No |
| OQ-capacity-planning-6 | Should a Cluster that must hold 1 ms p99 (target) through a zone loss plan at 60% of saturation? | (a) Operator choice (current); (b) mandatory | scalability-and-distributed-state | No |
| OQ-capacity-planning-7 | Should closing snapshots jitter stream closes across the grace period, as Drain does, and long-lived streams jitter their `timeout` end (OQ-scalability-and-distributed-state-6)? | (a) No, relying on client jitter W_rc (current); (b) jitter both over 30 s (target) | data-plane | No |
| OQ-capacity-planning-8 | Should Observability add a per-Node in-flight-unit gauge, a stream-share gauge and per-Route active-stream and body-size series? | (a) Yes, proposing `ruralz_node_inflight_units` and `ruralz_node_stream_share_bytes`; (b) access logs (current) | observability | No |
