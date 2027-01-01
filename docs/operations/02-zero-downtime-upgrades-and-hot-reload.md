# Zero-Downtime Upgrades and Hot Reload

## Summary

This document decides how Ruralz changes what runs without dropping traffic: Hot Reload, the Zero-Downtime Upgrade of `ruralzd` through `SO_REUSEPORT` and Drain ([ADR-0015](../adr/0015-zero-downtime-upgrades-so-reuseport.md)), rolling upgrades of Ruralz Control within N-1 skew, State Store upgrades, apiVersion migrations, rollback and verification. For operators changing production.

## Scope and non-goals

In scope: changing a running deployment. "Pack 8.2" names a [foundation pack](../_meta/foundation-pack.md) section.

Non-goals, with owners:

- Snapshot pinning, retirement and ending: [Data plane](../architecture/03-data-plane.md#configuration-snapshots-and-hot-reload).
- Control Stream, Rollouts, gates and fencing: [Control plane and GitOps](../architecture/04-control-plane-and-gitops.md) ([ADR-0007](../adr/0007-control-stream-protocol.md)).
- Versions, skew policy and upgrade order: [Release, versioning and compatibility](../engineering/04-release-versioning-and-compatibility.md).
- Restores and Region failover: [High availability and disaster recovery](04-high-availability-and-disaster-recovery.md).
- Per-Node limits, Helm objects and fields: [Data plane](../architecture/03-data-plane.md#bounded-resources), [Deployment topologies](01-deployment-topologies.md), [Configuration model](../architecture/02-configuration-model.md).
- Listener socket passing: Not planned; ADR-0015 keeps processes independent.

## Guarantees

These follow from P2, P4, P9 and P10 ([Vision](../vision/01-vision-and-positioning.md#principles)). Owned glossary terms (pack section 11):

| Term | Meaning |
|---|---|
| Hot Reload | One Node activating a new Revision without a restart: compile off the request path, then one atomic snapshot swap; in-flight requests keep their snapshot |
| Drain | Graceful shutdown of a Node: readiness fails, listeners stop accepting, GOAWAY is sent on HTTP/2 and HTTP/3, and in-flight requests finish within a bounded time |
| Zero-Downtime Upgrade | Replacing the `ruralzd` binary: the new process binds with `SO_REUSEPORT` and reports ready, then the old process Drains |

| ID | Guarantee |
|---|---|
| ZG-1 | A Hot Reload ends no in-flight request unless K + 1 = 3 further activations occur during it, K = 2 (target) ([Atomic swap](#atomic-swap)) |
| ZG-2 | A Revision failing the validation gate never changes what a Node serves |
| ZG-3 | With `net.ipv4.tcp_migrate_req=1`, an in-place handover refuses or resets no new TCP connection and balancer probes always see `/readyz` 200; without it, only handshakes needing a second SYN-ACK retransmission can be reset (hypothesis) |
| ZG-4 | A Drain signals every long-lived connection first and ends all work within 30 s of SIGTERM (target) |
| ZG-5 | A Ruralz Control upgrade changes no Node's active Revision or readiness and stays within N-1 skew |
| ZG-6 | A State Store upgrade degrades only its Cell, under each Policy's `failureMode` |
| ZG-7 | An apiVersion migration yields the same Revision digest and an empty `ruralz bundle diff` |
| ZG-8 | Every rollback this document owns takes three steps or fewer, chained paths included |

Not guaranteed: QUIC connections on UDP 8443 surviving the steering of a handover (OQ-system-overview-18) or of a Hot Reload that replaces their listener (OQ-data-plane-16), long-lived connections migrating, or Node-local state such as token buckets surviving a new process, which admits at most one extra ceiling per key (target) ([Stateless data plane](../architecture/11-scalability-and-distributed-state.md#stateless-data-plane)).

## Configuration hot reload

File-mode Nodes reload on a directory replacement, a settled change, SIGHUP or a new OCI digest, found by polling `RURALZ_CONFIG` ([Data plane](../architecture/03-data-plane.md#sources-last-known-good-and-drain)), Control-mode Nodes on a `Snapshot` or `Delta`, through one gate. A change that renders the active digest, such as a touched or reformatted file, activates nothing, counts nothing and logs at debug.

### Validation gate

The Node re-runs the [Configuration model](../architecture/02-configuration-model.md#validation-and-diff-semantics) checks with CI's library, then Node-only checks; the first failing step rejects the Revision with every finding it makes, sorted as diagnostics but with a failed signature first ([Activation](../architecture/03-data-plane.md#activation)): a `Nack` in Control mode with its first error's code, transient when not reproducible, or, in file mode, one rejected `ruralz_config_activations_total` count per rejected load with the code of its first error, parse and schema failures (RZ-CFG-001 to RZ-CFG-013) included. A file-mode load whose every failure is transient in the last column is retried with full-jitter backoff from 1 s to 60 s (target) until it activates or the source changes, a booting Node serving Last-Known-Good meanwhile ([Data plane](../architecture/03-data-plane.md#sources-last-known-good-and-drain)). Steps 2 and 3 skip an unsigned watched directory.

| Step | Check | Code on failure | Class in Control mode |
|---|---|---|---|
| 1 | Encoded size within the Node's limit, never below the CLI default | RZ-CFG-001 | Deterministic |
| 2 | Content matches the full `sha256:<64 hex>` digest, a `Delta` after patching | RZ-CFG-027 | Deterministic when reproduced, else transient |
| 3 | Ruralz Control's signature against Enrollment anchors, or Sigstore on OCI ([ADR-0017](../adr/0017-artifact-signing.md)) | RZ-CFG-033 | Deterministic |
| 4 | `storeEpoch` and `assignmentSeq` at or above the persisted pair; Environment and Cluster match the `EnrollResponse` | RZ-CFG-033 | Transient for a lower pair, which a stale replica sends; deterministic for a wrong binding |
| 5 | Every apiVersion served, every field, value and variable of an expression at or below the Node's schema level | RZ-CFG-007, RZ-CFG-024 | Deterministic |
| 6 | Re-validation from reference resolution onward | Any Configuration model code from that stage | Deterministic |
| 7 | Every resource uses only features this release serves and, on a Node in FIPS 140-3 mode, none uses HTTP/3 ([RZ-CFG-040](../architecture/02-configuration-model.md#error-codes)) | RZ-CFG-040 | Deterministic |
| 8 | Plugin artifacts fetched by digest and signed; ABI and exported Phases equal `spec.abi` and `spec.phases`, requested Capabilities a subset of `spec.capabilities`, ABI level at or below the Node's ([ADR-0005](../adr/0005-plugin-abi-v1.md)) | RZ-CFG-028, RZ-CFG-033 | Deterministic for a spec mismatch or a registry the egress guard refuses; transient for any other fetch failure or a level above the Node's, not reproducible ([rule 2](../engineering/04-release-versioning-and-compatibility.md#plugin-abi-versioning)) |
| 8 | The policy artifacts of `authz.opa` and `authz.cedar` fetched by digest and signed, their layers a policy artifact of their engine, compiled within the engine caps and the Revision-wide ceiling ([OPA and Cedar schemas](../architecture/08-security-and-identity.md#opa-and-cedar-schemas)) | RZ-CFG-054, RZ-CFG-053, RZ-CFG-046 | Transient for a registry that does not answer, not reproducible; deterministic otherwise |
| 8 | [content pinned by digest](../architecture/02-configuration-model.md#content-pinned-by-digest) read from the artifact cache or fetched, a pinned `image` signed, all within the source size limit, matching their pins and passing the rules of their fields and of the Routes that need them | RZ-CFG-063, RZ-CFG-001, RZ-CFG-027, RZ-CFG-005, RZ-CFG-061, RZ-CFG-062, RZ-CFG-064 | Transient for RZ-CFG-063 while a registry or the relay does not answer, not reproducible; deterministic otherwise |
| 9 | Every `secretRef` resolves on this Node, and each resolved State Store URL passes the transport rules | RZ-CFG-026, RZ-CFG-042 | Transient, not reproducible: both depend on values only this Node resolves |
| 10 | Compile Routers, Filter Chains, CEL and Plugins once per digest | The failing check's code | Deterministic; transient for a Plugin that compiles or configures past its timeout (RZ-CFG-047, RZ-CFG-051) or finds no room beside the compiled code of older snapshots (RZ-CFG-049) |
| 11 | Bind added or changed listeners; a reused port's CBPF program steers to the new socket before the old one closes | RZ-CFG-039 | Transient |
| 12 | Warm new connection and Plugin pools | None: a pool that does not fit warms to 0, and one of a proxy-wasm filter serves after a while with the instances that have [started](../architecture/05-wasm-plugin-system.md#start); `RZ-PLG` under `failureMode` follows | Not applicable |
| 1 to 12 | All within one compile deadline, 60 s (target), the Control-mode ACK timeout; the message names the Policies and Plugins whose Filters were not built by then | RZ-CFG-044 | Transient |
| Any | A panic, or an error without an RZ code, recovered at the activation boundary; the Node logs it with its stack | RZ-CFG-045 | Deterministic once reproduced |

Operators MUST NOT roll out a Plugin needing an ABI level some Node of the Cluster lacks: such Nodes are quarantined.

### Atomic swap

After the gate the loader follows [Compile before swap](../architecture/01-system-overview.md#compile-before-swap); the candidate it writes under `${RURALZ_DATA_DIR}/lkg/` becomes Last-Known-Good on activation in file mode, at the promoted digest in Control mode (pack 8.2).

Requests pin their snapshot until `onLog`; beyond K = 2 retired snapshots (target), [Data plane](../architecture/03-data-plane.md#configuration-snapshots-and-hot-reload) ends the oldest's streams at once and work still pinned 30 s later (target) with `RZ-RT-014`. The latest pending Revision waits for that snapshot's release, at most rule 6's bound there (target), within the 60 s ACK timeout (target) while the largest Plugin `limits.timeout` is under 23 s.

An `all-at-once` Rollout, or file-mode Nodes sharing a source, reach a third activation together, a rollback and re-rollout sufficing: up to 20,000 streams per Node (target) close in one second, 20 million per 1,000-Node Cell (hypothesis), until OQ-zero-downtime-upgrades-and-hot-reload-10 jitters them.

An activation shares the cores with live traffic: compile workers yield every 100 µs (target), so no request waits behind a compile slice.

### Partial failure

A Node never activates part of a Revision:

| Where | What happens | What the operator sees |
|---|---|---|
| One Node, before the swap | Rejected; the active Revision keeps serving | The `Nack` code in `ruralz rollout status` |
| One Node, after the swap | The write of the candidate, or of an artifact it needs, fails, as on a full disk | Drift of kind Last-Known-Good |
| Some Nodes, Control mode | Deterministic NACKs fail the gate; transient ones retry, then quarantine; over max(1, 5% of a batch) lagging fails it (target) | `rolled-back` with `autoRollback: true`, else `paused` |
| Some Nodes, file mode | Rejecting Nodes keep the old Revision | `ruralz_config_revision_info{role="active"}` differs |

### Plugin hot-swap

A Plugin changes only through a new Revision, so its swap is this Hot Reload ([Hot-swap lifecycle](../architecture/05-wasm-plugin-system.md#hot-swap-lifecycle), [ADR-0005](../adr/0005-plugin-abi-v1.md)): compiled once per digest and memory limit, new pools warm to what the calls of their Policies had busy at once within the last minute plus headroom (target) within the Node-wide cap and 10% swap headroom (target); earlier requests keep their snapshot's pools through `onLog`. A cold compile of a 2 MiB Plugin takes up to 1 s on one core (hypothesis), delaying only the ACK.

### Hot Reload versus restart

| Change | How it takes effect |
|---|---|
| Any Bundle resource, listeners and TLS certificates included | Hot Reload |
| `secretRef` values from `file`, `kubernetes` or `vault` | Rotation in place ([secretRef](../architecture/02-configuration-model.md#secretref)) |
| `env` secrets, `RURALZ_*` settings, file-mode trust policy | Handover, or Drain and restart |
| Gateway `spec.stateStore` | Hot Reload, as a [State Store upgrade](#state-store-upgrades) |
| Control-mode trust | A `TrustUpdate`, without a restart: its keys verify the next delivery, its Plugin trust policy the next activation |
| The `ruralzd` binary | Handover in place; Drain and restart on Kubernetes |

## Binary upgrades

A Zero-Downtime Upgrade follows [ADR-0015](../adr/0015-zero-downtime-upgrades-so-reuseport.md): `SO_REUSEPORT`, drain and readiness gating, and no listener socket passing. [Upgrade order](../engineering/04-release-versioning-and-compatibility.md#upgrade-order) moves Ruralz Control first, then Nodes from N-1 to N.

| Path | Where | Mechanism | Capacity during the upgrade |
|---|---|---|---|
| In-place Zero-Downtime Upgrade (handover) | VMs with systemd (T5), file-mode hosts (T2), edge sites (T6) | A second process on the same host and `${RURALZ_DATA_DIR}`; `SO_REUSEPORT` with CBPF pinning and steering | Unchanged; ceilings shared |
| Drain and restart; not a Zero-Downtime Upgrade | Kubernetes (T4) | StatefulSet rolling update: preStop, Drain, new Pod | Minus up to `maxUnavailable` Pods, set to the PodDisruptionBudget: one zone's share at minimum scale (target) |

Containers hand over the same way when the new `ruralzd` container joins the old one's network namespace, shares its data volume and runs as the same user.

With `SO_REUSEPORT` alone, a reload fails the connections still queued on a listener socket when that socket closes (hypothesis). Steering alone still resets handshakes begun before the swap and children completing between the last `accept()` and `close()`; step 5's linger and `tcp_migrate_req` close that gap.

### In-place handover

*Figure 1: the `SO_REUSEPORT` handoff between `ruralzd` processes, then the old process's Drain.*

```mermaid
sequenceDiagram
    autonumber
    participant PM as Operator or process manager
    participant Old as Old ruralzd, lock holder
    participant K as Kernel reuseport groups
    participant New as New ruralzd
    participant C as Clients and balancer probes
    participant CT as Ruralz Control
    Old->>K: at startup and after every bind, CBPF program selecting its own sockets
    PM->>New: start the target binary with the same RURALZ_DATA_DIR
    New->>New: live lock holder found, enter handover
    New->>New: verify and compile the holder's candidate, resolve secretRef values
    New->>K: bind listener and admin ports with SO_REUSEPORT, no listen yet
    New->>New: warm pools, readiness checks pass
    New->>Old: ready message on the Unix socket with version, format markers, active digest
    alt unknown format marker, older candidate, or 60 s timeout
        Old-->>New: refused with a reason, New exits holding no listening socket
    else accepted
        Old-->>New: accepted, with live connection, unit, buffer, Plugin memory and RSS usage and its watchdog interval
        New->>K: listen on TCP ports and bind UDP 8443, still pinned to Old
        Old->>K: swap each CBPF program to select the new sockets, 9901 included
        Old-->>C: GOAWAY on QUIC connections
        Old->>Old: keep accepting for the 3 s linger, target
        Old->>Old: close idle admin connections, Connection close on admin responses
        Old->>K: close listeners, tcp_migrate_req moves any rest, QUIC connections closed
        Old->>Old: Drain start, readyz 503 seen by no probe
        Old->>CT: last Heartbeat with draining, close the Control Stream
        Old-->>New: file lock released at Drain start
        New->>CT: dial 8091, Hello, superseding any old stream
        CT-->>New: nothing, a Delta or a Snapshot
        C->>K: new connections and probes
        K->>New: every new connection
        Old-->>C: GOAWAY, WebSocket close 1001 and SSE end, jittered
        Old->>Old: finish in-flight work by the deadline, flush, exit
    end
```

1. **Start** with the same `RURALZ_CONFIG`, `RURALZ_DATA_DIR` and effective user ID, as `SO_REUSEPORT` requires ([source](https://man7.org/linux/man-pages/man7/socket.7.html)); a live lock holder means handover ([handover rules](../architecture/01-system-overview.md#hot-reload-rollout-and-zero-downtime-upgrade)).
2. **Boot** the holder's active Revision from its verified candidate without the boot wait (pack 8.2), through the full gate; when the holder has no active Revision, boot by the file-mode order instead, the source, else Last-Known-Good, in Control mode Last-Known-Good alone, since only the lock holder dials Ruralz Control. From `accepted` until its Drain the holder activates nothing, so a source change waits for the new process.
3. **Bind, not listen.** Binding each `listeners` `port` and `admin.port` catches port errors; listening only once accepted queues nothing on a process that may exit. UDP has no listen step, and a socket joins its group as it binds. So of the UDP port of an `http3` listener the new process only checks here that it may bind it, closing that socket again, and binds it for good once accepted. The new process skips the probe bind a starting lock holder runs ([Listeners and protocols](../architecture/03-data-plane.md#listeners-and-protocols)), since the holder's sockets listen on these ports. The holder's `SO_ATTACH_REUSEPORT_CBPF` programs, one per group with UDP 8443 included, select its own sockets until step 5.
4. **Gate.** The [handover protocol](#handover-protocol) runs over the owner-only `${RURALZ_DATA_DIR}/handover.sock`, the peer's user checked by `SO_PEERCRED`; probes meanwhile reach only the holder, `/readyz` 200. The gate lasts 60 s (target) from the new process's start: it connects to the socket, retrying every 1 s (target) while the socket is missing or unanswered, and exits 1 when not accepted in time. If the holder exits first, the new process takes the lock, listens and, as in step 7, reads `RURALZ_CONFIG`.
5. **Steer.** Accepted, the new process listens; the holder swaps each program to select it through `golang.org/x/sys/unix`, keeps accepting for a 3 s linger (target), covering handshakes begun before the swap and one SYN-ACK retransmission, then closes its listeners, 9901 included, before its Drain releases the lock. A QUIC connection cannot follow, since from the steering on the kernel gives its packets to the new process: the holder sends it a GOAWAY as it steers and closes it with its listeners, and its client connects again. Hosts SHOULD set `net.ipv4.tcp_migrate_req=1` (Linux 5.14+, per network namespace), complementing steering, so closing migrates queued children and in-progress handshakes to the new socket, by hash despite CBPF. A new process that sends no `listening` within 10 s (target) of `accepted`, or whose socket closes first, aborts the handover; one lost during the linger, its socket closed, makes the holder re-pin each group to its own sockets, skip its Drain and keep serving. As it listens, the new process also starts its [event sources](../architecture/07-multi-protocol.md#limits-of-an-event-source), beside those of the holder, which read on until its Drain, Planned (M4: Event ingress).
6. **Move readiness.** During the linger, closing idle admin connections and answering in-flight admin requests with `Connection: close` moves keep-alive health checkers to the new process, so no balancer sees the Drain's 503.
7. **Move identity.** At Drain start the old process sends a last `Heartbeat` with `draining`, closes its Control Stream and releases the lock; the new one takes it, in file mode reads `RURALZ_CONFIG` at once and activates it when its digest differs from the active one, and in Control mode dials 8091 with `Hello`, which any replica takes at once: the new stream supersedes the old one, wherever that one is still held ([Admission on 8091](../architecture/04-control-plane-and-gitops.md#admission-on-8091)). A failed dial is repeated with full jitter, base 1 s, cap 60 s (target), the Node staying ready (pack 8.5). Only the lock holder writes Last-Known-Good (pack 8.11).
8. **Drain** on the handover timeline below.

A stop signal during a handover ends it in order. A new process that does not hold the lock exits 0 at once, closing its sockets; one already listening and steered Drains like any holder. A holder signaled before `accepted` answers `refused` with `draining` and Drains; after `accepted` it finishes steering, then Drains on the handover timeline, or on the stop-signal timeline when the new process is lost during the linger and the holder keeps serving. A process already in its handover Drain counts a stop signal as its first.

Local token buckets and the rate-limit key table stay behind: both processes keep full buckets within the one-extra-ceiling bound (OQ-traffic-management-and-resilience-22). In Control mode, `accepted` carries the Node count the holder uses, so the new process derives the same per-Node ceilings before it listens. Without a count, until its first `HeartbeatReply`, derived ceilings take the full limit under the clamp max(1, `requests` / 100) (target), reason `node_count_unknown`. While the first of two addresses of `RURALZ_CONFIG` serves the Node no Control Stream, `accepted` also says for how long and which one the Node uses, so an upgrade neither starts the wait for the [second address](../architecture/04-control-plane-and-gitops.md#a-second-address) anew nor sends the Node back to the first too early, Planned (M4: Multi-region).

Node-wide ceilings are shared: the new process admits each ceiling minus the holder's reported `usage`, under a soft memory limit it sets with `debug.SetMemoryLimit` on each usage report ([source](https://pkg.go.dev/runtime/debug#SetMemoryLimit)): 90% of its cgroup's memory limit minus the holder's `rssBytes` (target), or, without a cgroup limit, `GOMEMLIMIT` minus `rssBytes`, and none with neither. It restores its own setting once the holder is gone. Hosts MUST fit two processes ([Capacity planning](03-capacity-planning.md#headroom-and-failure-capacity)), and State Store client limits MUST cover both:

```text
Two processes   host ≥ 2 × container                                              (hypothesis)
Shared          20,000 TLS connections × 96 KiB = 1.9 GiB, never doubled          (target)
State clients   2 pipelined + 8 dedicated per shard per process; server limit
                10 × (N_serving + Nodes in handover) per shard                    (target)
```

Plugin memory moves to the new process with the connections. An idle Plugin instance keeps its memory reserved ([Default limits](../architecture/05-wasm-plugin-system.md#default-limits)), so right before each usage it reports, `accepted` included, the holder closes idle instances while two amounts together exceed `limits.maxPluginMemoryBytes`: what its instances reserve, and what its pools needed in the last minute, which the same traffic will need in the new process. The pools with the most idle memory to spare give back first, and each keeps its peak busy count plus the pool manager's idle headroom, max(1, 25% of busy) (target). Until the holder steers, that is the peak of the last minute (target), since it still takes every connection and the handover can be aborted; from then on it is the peak of the last 2 s (target), so the memory follows the connections that leave.

On a Node whose pools need at most half of the cap, both processes thus have room for their instances throughout. On any other, a request can meet `RZ-PLG-004` in the new process until the old one has given back enough, and a burst after 2 s (target) of quiet can meet `RZ-PLG-005` in the old one while its pool grows again. The instances the new process warms before `ready`, 1 per pool (target), come on top, since it learns the holder's usage only with `accepted`: until the holder has given back as much, the two processes can exceed the cap by that memory.

### Handover protocol

`ruralz.handover.v1` messages are newline-delimited JSON ([Versioned surfaces](../engineering/04-release-versioning-and-compatibility.md#versioned-surfaces)): each line is one JSON object of at most 64 KiB whose `type` member names the message (`ready`, `refused`, `reload`, `accepted`, `usage`, `listening` or `released`) beside the members below. `markers` maps each format to its identifier, `{"handover":"ruralz.handover.v1","lkg":"ruralz.lkg.v1","holder":"ruralz.holder.v1","canonical":"ruralz.canonical.v1"}`. Readers ignore unknown members; an unknown `type`, a missing marker or an identifier the holder does not read is refused with `unknown_marker`.

| From | Message | Meaning |
|---|---|---|
| New process | `ready` with `version`, `pid`, `markers` (`handover`, `lkg`, `holder`, `canonical`) and `activeDigest` | Verified, compiled, warmed and bound, not listening |
| Holder | `refused` with `reason` `unknown_marker`, `older_candidate` (left by a failed candidate write, or no candidate on an active holder), `draining` or `busy` (another new process's handover is in progress) | The new process exits 1 holding no listening socket |
| Holder | `reload` with `digest` | A newer holder candidate: reload it, then send `ready` again |
| Holder | `accepted` when `activeDigest` is the holder's, or for any ready new process while the holder has no active Revision, then `usage` every 1 s (target) | `connections`, `inflightUnits`, `bufferedBytes`, `pluginMemoryBytes`, `rssBytes` for shared ceilings; on `accepted` alone, `watchdogUsec`, the holder's watchdog interval in whole microseconds, sent only while it runs a watchdog ([Handover under systemd](#handover-under-systemd)): absent, null or 0 means none, and a negative value or one no Go `time.Duration` holds makes the new process exit 1 as when refused; in Control mode also `nodeCount`, the published Node count the holder uses, with its `count` and, while the holder received none since it started, `stale` true; absent while it has none; and `controlAbsence`, Planned (M4: Multi-region), absent while the first address of `RURALZ_CONFIG` serves the Node or is its only one, with that `address`, the whole `seconds` since it began to fail the Node, and `second` true while the Node uses the second address: a new process with another first address ignores it, and `seconds` below 0 or beyond a Go `time.Duration` make it exit 1 as when refused |
| New process | `listening` | Its sockets joined the groups; the holder steers to them |
| Holder | `released` | Lock released at Drain start |

A holder that is activating a Revision answers a `ready` once that activation ends, with `accepted` or `reload`. Before `accepted` it also waits until no socket a Hot Reload replaced lingers, at most the 3 s linger (target): the kernel moves the last socket of a reuseport group into the place of one that closes, so a holder socket closing while the new process's socket is in its group would move that socket to a position no program selects.

### Handover under systemd

Linux `ruralzd` archives ship a systemd unit and helper ([T5](01-deployment-topologies.md#t5-and-t6-vms-with-systemd-and-edge-sites)), so `systemctl reload ruralzd` after a binary replacement runs this handover. Under `Type=notify`, a process that took the lock at start sends `READY=1` after its first boot attempt, ready or not, with `STATUS=` naming the readiness reason, so a start never waits on usable configuration (pack 8.2); a handover successor sends nothing, watchdog pings included, until it takes the lock, then `MAINPID=<pid>`, `READY=1` and its `STATUS=`, which replaces its predecessor's. `STATUS=` then follows every readiness change: `STATUS=ready rev-<12 hex>`, `STATUS=not ready: <reason> <code> <detail>` with reasons joined by a semicolon and a space, or `STATUS=draining`, always one line cut to fit systemd's 4,096-byte message ([source](https://github.com/systemd/systemd/blob/main/src/core/manager.c)).

Only a Drain that a stop signal starts sends `STOPPING=1`, at its start. Under `NotifyAccess=all`, systemd would take one from a process that handed over as the unit stopping, ignore the successor's `READY=1` and stop the unit once `ExecReload` ends ([source](https://github.com/systemd/systemd/blob/main/src/core/service.c)), so a process that handed over sends no notification from its Drain's start, before it releases the lock and so before the successor's `MAINPID=`: the unit keeps serving through the successor, and a `WATCHDOG=1` from it would hide a hung successor.

A process runs a watchdog when `WATCHDOG_USEC` sets an interval and `WATCHDOG_PID` is unset or names it, as `sd_watchdog_enabled(3)` reads them ([source](https://www.freedesktop.org/software/systemd/man/latest/sd_watchdog_enabled.html)); the unit sets `WatchdogSec=30s` (target). The watchdog sends `WATCHDOG=1` as soon as the admin server, retirer and activation loop have each run, then every half interval while each has run within the interval. A process that took the lock at start starts it at boot.

systemd sets both variables for the `ExecStart=` process only ([source](https://github.com/systemd/systemd/blob/main/src/core/service.c)), so a successor the `ExecReload=` helper starts has none of its own. A holder that runs a watchdog therefore sends its interval in `accepted` as `watchdogUsec`, and a successor whose environment enables no watchdog runs its own with that interval; one whose environment enables one keeps it, and one whose `accepted` carries no interval, from a holder without a watchdog, runs none. A successor starts its watchdog only once it has taken the lock and sent `MAINPID=`, `READY=1` and its `STATUS=`. Its predecessor, pinging every half interval until its Drain starts, leaves the unit's watchdog at least half an interval, and the successor's first ping goes as soon as its parts have run. As the next holder it sends that interval on, so the successor of every reload feeds the unit's watchdog.

The `integration` job of the [PR pipeline](../engineering/03-testing-and-quality-strategy.md#pr-pipeline) runs an `integration`-tagged test in `test/t5`: `systemd-analyze verify` on a copy of the unit whose `/usr/local/bin/` paths name the helper and a stand-in `ruralzd`, and on one of `ruralz-control.service`, failing on a warning about a unit as on an error, and `systemd-sysusers` with both sysusers.d entries against a temporary root. The [topology suite](../engineering/03-testing-and-quality-strategy.md#topology-suite) installs both units on a VM and runs this reload under load with a second version of `ruralzd`, reading every notification. The helper's own unit tests run in `internal/tool/releasekit`.

### Node count during upgrades

Handovers, Drains and replica replacements restart Control Streams. `clusterNodeCount` records each Node's qualification per `node.id` in committed state, and only a qualified Node missing three heartbeats (target) lowers it ([Replica roles](../architecture/04-control-plane-and-gitops.md#replica-roles)), so a Node that reconnects within three heartbeats stays counted. A handover's successor does: its stream supersedes the draining one at once, on every replica ([Admission on 8091](../architecture/04-control-plane-and-gitops.md#admission-on-8091)), and it keeps the `node.id` and with it the qualification. In-place handovers therefore need no pacing.

A Node replaced by Drain and restart, such as a Pod or a rebooted host, can outlast three heartbeats. Each such Node lowers the count until it has qualified again, which raises derived ceilings and hot-key GCRA calls until breakers open. Derived-ceiling Clusters therefore MUST restart at most 10% of Nodes per 10 minutes (target), about 100 minutes per Cluster (hypothesis); declared ceilings ([T4](01-deployment-topologies.md#t4-kubernetes-with-helm-hpa-and-crds)) need no pacing.

### Drain timeline defaults

A Drain starts on SIGTERM or SIGINT (`ruralz node drain` sends SIGTERM), an accepted handover, or a part of the Node that stops after boot, which keeps the SIGTERM timeline without `STOPPING=1` and exits 1 ([Process and concurrency model](../architecture/03-data-plane.md#process-and-concurrency-model)), with fixed defaults; a second signal jumps to the deadline and later ones do nothing, and a Drain no signal started counts the first as its first. At its start the source stops: nothing more activates and a pending Revision is dropped. A handover's Drain starts after the linger, its `/readyz` failure unseen since step 6 moved every probe connection, skips the accept window and sends no notification, `STOPPING=1` included ([Handover under systemd](#handover-under-systemd)).

A Node that never answered `/readyz` with 200 and has no client listener bound skips the accept window too and exits after the flush. SIGHUP never starts a Drain, and SIGPIPE is ignored, so a closed stdout drops log lines instead of ending the process ([Data plane](../architecture/03-data-plane.md#sources-last-known-good-and-drain)).

```text
Offset from SIGTERM   Step and default
Handover              Drain from the linger's end; deadline 20 s later, 23 s after steering (target)
Before, Kubernetes    preStop sleep hook: 5 s                                           (target)
0 s                   readiness failure at once: /readyz returns 503 draining;
                      STOPPING=1 after a stop signal; in Control mode the last
                      Heartbeat sets draining and the Control Stream closes,
                      within 1 s; lock, holder.json and admin.json released             (target)
0 to 23 s             the event sources take no more messages and end their work on
                      those that they have, Planned (M4: Event ingress)                 (target)
0 to 5 s              accept window while balancers observe /readyz: 5 s                (target)
5 s                   stop accepting: each client listener's dispatching listener
                      closes, so its server shards take no new connection; its UDP
                      socket refuses new QUIC connections and stays open for those
                      it has                                                            (target)
5 to 15 s             the K = 8 server shards of each listener shut down one at a
                      time, shard i of every listener at one uniformly random time
                      within the i-th eighth of the 10 s jitter window: its Shutdown
                      sends one HTTP/2 GOAWAY (NO_ERROR) on each of its connections
                      and closes its idle HTTP/1.1 ones, and each of its busy
                      HTTP/1.1 connections gets Connection: close on its next
                      response; its HTTP/3 shard sends one
                      GOAWAY on each of its QUIC connections and closes each once it
                      runs no request, 5 s after its last response at the soonest;
                      The going-away signals to long-lived
                      connections, spread uniformly                                     (target)
23 s                  messages of event sources without a result go back to their
                      brokers, whose consumers have 2 s to confirm what is done and
                      to leave their groups, Planned (M4: Event ingress)                (target)
25 s                  Drain deadline, 20 s after stop-accepting: remaining work ends
                      with RZ-RT-016 through the Data plane ending protocol             (target)
25 to 27 s            the last requests end, the admin server stops and the clients
                      of message brokers close once their messages are confirmed,
                      2 s at most; the connections still open 1.5 s after the
                      deadline close                                                    (target)
25 to 29 s            once that is over, at 27 s at the latest: the last writes to the
                      State Store, those of the post-commit queue, 2 s at most          (target)
25 to 30 s            once those are over, at 29 s at the latest whatever the State
                      Store does: the last telemetry, 1 s at least, then exit 0; exit
                      bound 30 s after SIGTERM                                          (target)
Kubernetes            terminationGracePeriodSeconds 45 s                                (target)
systemd               TimeoutStopSec 40 s                                               (target)
```

The Drain sends one GOAWAY per HTTP/2 connection, not the RFC 9113 pair ([source](https://www.rfc-editor.org/rfc/rfc9113.html)), and one per HTTP/3 connection: a request that crosses it on the way is refused with `H3_REQUEST_REJECTED`, so its client may send it again on a new connection ([source](https://www.rfc-editor.org/rfc/rfc9114.html#section-5.2)). `Server.Shutdown` closes a server's listeners and idle connections and sends every one of its GOAWAYs at once, and ignores hijacked connections such as WebSockets ([source](https://pkg.go.dev/net/http#Server.Shutdown)). So each client listener serves through K = 8 `http.Server` shards (target) that share the handler: a dispatching listener accepts every connection and hands it round-robin to the shards' channel-fed listeners, in one turn order every client listener of the Node shares, so shard i of every listener together holds an eighth of the Node's connections, and the Drain shuts the shards down one at a time across the window. A listener with `http3: true` has K HTTP/3 shards beside them, which its QUIC connections join in the same turn order. Clients thus reconnect in K waves, without a per-connection GOAWAY API or the banned `golang.org/x/net/http2` Server.

The Node keeps a registry of its long-lived streams and sessions, hijacked connections included, since a GOAWAY ends none of them. At stop-accepting the Drain gives each a uniformly random time within the jitter window, and one that opens later a time within what is left of it. A stream told to go away ends behind the chunk in hand, in the words of its protocol. A model's completion and a gRPC call end by themselves and are not told, and a Drain that a second signal sends to its deadline tells none.

What still runs at the deadline cannot take the time of the Node's last writes, such as Quota settlements, access records and spans. After 1.5 s (target) the Node closes the client connections still open, so a request whose client takes nothing ends there and still leaves its own records. After 2 s (target) the last writes begin whatever still runs, such as an admin request that hangs or a message that its broker does not confirm.

A State Store that is slow or does not answer cannot take the time of the last telemetry. The post-commit queue has 1.9 s (target) for its writes, then the Node drops what is left and counts it in `ruralz_state_writes_dropped_total`. At 2 s (target) telemetry begins whatever the State Store still does, so it also reports these drops.

Kubernetes runs preStop before SIGTERM inside the grace period ([source](https://kubernetes.io/docs/concepts/containers/container-lifecycle-hooks/)), 30 s by default ([source](https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/)), too short here:
`terminationGracePeriodSeconds` MUST exceed the preStop wait plus the exit bound (Drain deadline plus flush), 45 s against 5 s plus 30 s (target), as `TimeoutStopSec` exceeds 30 s (target).
preStop covers EndpointSlice updates, which by analysis run concurrently with termination ([source](https://kubernetes.io/docs/concepts/services-networking/endpoint-slices/)).
External balancers MUST detect a failed `/readyz` within the accept window, probe interval times unhealthy threshold at most 5 s (target); slower ones meet refused connections.
Routes with a `timeout` above the 20 s request deadline (target) are cut at it.

*Figure 2: drain timeline defaults on Kubernetes, seconds from Pod deletion (target).*

```mermaid
gantt
    title Drain timeline defaults, seconds after Pod deletion (target)
    dateFormat X
    axisFormat %M:%S
    section Kubernetes
    preStop sleep while EndpointSlices update :k1, 0, 5s
    terminationGracePeriodSeconds             :k2, 0, 45s
    section Readiness
    Ready and serving                         :r1, 0, 5s
    readyz returns 503 after SIGTERM          :r2, 5, 30s
    section Listeners
    Accept window for balancer probes         :l1, 5, 5s
    Stopped accepting                         :l2, 10, 25s
    section HTTP/1.1, HTTP/2 and HTTP/3
    Shard shutdowns in 8 jittered waves       :g1, 10, 10s
    section Long-lived connections
    WebSocket 1001 and SSE end, jittered      :s1, 10, 10s
    section In-flight work
    Requests finish before the deadline       :w1, 10, 20s
    What still runs ends, 2 s at most         :w2, 30, 2s
    Last State Store writes, 2 s at most      :w3, 32, 2s
    Last telemetry, 1 s at least              :w4, 34, 1s
    section Margin
    Exited, margin before SIGKILL             :m1, 35, 10s
```

### Long-lived WebSocket and SSE connections

Long-lived connections never migrate, so they end early with a jittered reconnect signal ([Termination per protocol](../architecture/07-multi-protocol.md#termination-per-protocol)). The connections of devices and the event sources are Planned (M4: Event ingress); close 1012 is OQ-zero-downtime-upgrades-and-hot-reload-8.

| Traffic | At stop-accepting | Within the 10 s jitter window (target) | At the drain deadline |
|---|---|---|---|
| WebSocket sessions | Keep flowing | Close 1001 Going Away to client and Upstream ([source](https://www.iana.org/assignments/websocket/websocket.xhtml)), in a [`close` envelope](../architecture/07-multi-protocol.md#end-of-a-multiplexed-session) with `RZ-RT-016` where clients share the connection. The service of a GraphQL subscription, on a session or not, hears that nobody waits for it any more ([End of an operation](../architecture/07-multi-protocol.md#end-of-an-operation)) | Closed. A [shared connection](../architecture/07-multi-protocol.md#end-of-a-shared-connection) gets its close 1001 here, and is cut 1 s (target) later |
| SSE subscriptions on non-`ai` Upstreams | Keep flowing | End with a `retry` jittered from 1 to 10 s (target); clients resume with `Last-Event-ID` ([source](https://html.spec.whatwg.org/multipage/server-sent-events.html)), and those of a GraphQL subscription, which has no such ID, subscribe again | Ended |
| AI completions over SSE from `ai` Upstreams | Keep flowing: a cut without usage charges the full reservation (pack 8.9) | Keep flowing | Ended; charged per pack 8.9 |
| gRPC streams | GOAWAY; new calls go elsewhere | Keep flowing | Trailers with `UNAVAILABLE` |
| Connections of devices on `mqtt` and `mqtts` [listeners](../architecture/07-multi-protocol.md#mqtt-listeners) | Keep flowing; a device that is not signed in yet gets CONNACK 0x88, server unavailable, or on 3.1.1 return code 3 | MQTT 5 DISCONNECT 0x8B, or on 3.1.1 a close, once the messages at work have their answers | The same for those still open, then closed |
| [Event sources](../architecture/07-multi-protocol.md#limits-of-an-event-source) | Take no more messages from the start of the Drain on, but for those that an [MQTT broker still has](../architecture/07-multi-protocol.md#reading-an-mqtt-broker) for the Node; those at work go on | A source whose last message has ended commits its position and leaves its group, so other Nodes go on from there | Ended 2 s before it (target), for the goodbye to their brokers; a message without a result comes again on another Node |
| Other requests | Keep flowing until their listener shard shuts down | At their shard's jittered shutdown: GOAWAY on an HTTP/2 or HTTP/3 connection, an idle HTTP/1.1 connection closed, `Connection: close` on a busy one's next response; requests finish | 503 `RZ-RT-016` before commit, else a reset |

```text
Reconnects   a Node holding 20,000 sessions sends about 2,000 per second over the
             window; a step of M Nodes adds M × 2,000 per second to the others  (hypothesis)
```

### Kubernetes Drain and restart

On T4, an image change replaces Pods ([T4](01-deployment-topologies.md#t4-kubernetes-with-helm-hpa-and-crds)): preStop and SIGTERM follow the [Drain timeline](#drain-timeline-defaults), and the new Pod boots from the same `${RURALZ_DATA_DIR}` volume by pack 8.2, gating the next step on `/readyz`.

Each step replaces up to `maxUnavailable` Pods, M, one zone's share at minimum scale (target); a PodDisruptionBudget limits evictions, not the StatefulSet's rolling update. Kubernetes below 1.37 ignores a StatefulSet's `maxUnavailable` by default, so there M is 1 ([source](https://kubernetes.io/docs/reference/command-line-tools-reference/feature-gates/)). Operators MUST first add M Pods or confirm spare capacity, and halt on a zone incident, so a step plus a zone loss keeps survivors under 80% CPU (target). The chart's rolling update cannot pace to 10% of Nodes per 10 minutes, so on T4 a derived-ceiling Cluster MUST declare per-Node ceilings before an image change ([above](#node-count-during-upgrades)).

```text
Step         M of N Nodes out for 40 to 45 s; update takes ceil(N / M) × 45 s      (hypothesis)
Example      declared ceilings, N = 1,000, minReplicas 300, three zones:
             M = 100, 10 steps, 7.5 min                                        (hypothesis)
Reconnects   M × 2,000 per second: 200,000 per second onto 900 Nodes              (hypothesis)
```

### Node lifecycle during an upgrade

*Figure 3: one Node through an upgrade or binary rollback.*

```mermaid
stateDiagram-v2
    state "Serving on the running binary, one process holds the lock" as ServingOld
    state "Overlap, target process verifying, compiling and warming, not listening" as Overlap
    state "Handing over, new connections steered to the target process" as Handover
    state "Serving on the target binary, any old process finishing its Drain" as ServingNew
    state "Draining before replacement" as Draining
    state "New Pod booting on the target binary" as Booting
    state "Detached, serving Last-Known-Good" as Detached
    state "Not ready" as NotReady
    [*] --> ServingOld
    ServingOld --> ServingOld: Hot Reload of a new Revision
    ServingOld --> Overlap: in-place upgrade or rollback, target process started
    Overlap --> ServingOld: refused or timed out, target process exits
    Overlap --> Handover: ready message accepted, listen, CBPF swapped
    Handover --> ServingNew: readiness, lock and Control Stream moved
    ServingOld --> Draining: Kubernetes rolling update, preStop then SIGTERM
    Draining --> Booting: old Pod exited
    Booting --> ServingNew: Revision loaded, Control Stream up
    Booting --> Detached: Control Stream absent after the boot wait
    Booting --> NotReady: no usable configuration, or RZ-CFG-024 on an N-1 target
    Detached --> ServingNew: Control Stream up
    NotReady --> ServingNew: Revision without N-only fields activated
    ServingNew --> [*]
```

### Skew and the binary rollback limit

Nodes follow the [skew policy](../engineering/04-release-versioning-and-compatibility.md#control-plane-and-data-plane-version-skew); Rollouts with fields newer than the oldest Node serves are refused (RZ-CFG-024). Rollback to N-1 works only while the active Revision and Last-Known-Good lack N-only fields; otherwise the N-1 process NACKs with RZ-CFG-024, stays not ready and is refused a handover ([Binary rollback limit](../engineering/04-release-versioning-and-compatibility.md#binary-rollback-limit)). Operators SHOULD soak N before adopting a new field and SHOULD NOT upgrade Nodes during a Rollout to their Cluster.

File-mode Nodes that read an OCI reference are upgraded, all of them, before the first Revision with a [pinned file](../architecture/02-configuration-model.md#content-pinned-by-digest) is pushed there. The file is a layer of its own in the artifact, and an older release refuses an artifact with one: RZ-CFG-027 for its layout, or RZ-CFG-040 for the field. Such a Node keeps the Revision it runs and does not pull the artifact again, so it serves another Revision than the upgraded Nodes ([Partial failure](#partial-failure)). Before a return to the older release, push a Revision without pinned files.

## Control plane upgrades

Upgrades follow [Ruralz Control upgrades](../engineering/04-release-versioning-and-compatibility.md#ruralz-control-upgrades), whichever driver the Control Store has ([ADR-0006](../adr/0006-control-store-raft-boltdb.md)). N is the newest binary minor; until finalize the Control Store version stays N-1, and replicas write N-1 formats at N-1 schema levels. One minor at a time:

1. **Prepare.** Every replica reported a snapshot at the Control Store version, and every Node runs N-1 by the version `ruralz node list` shows from its `Hello` (upgrade any N-2 Node to N-1 first); take `ruralz control backup` with `--revocation-list-file` and pause `ruralz bundle push`.
2. **One replica at a time.** Move leadership off (`POST /api/v1/replicas/{serverId}/transfer`), replace the binary with N, and await `/readyz` on 9902, Raft catch-up and a recovered `ruralz_control_connected_nodes`; three voters keep a quorum of two. With the Control Store in PostgreSQL a replica that is ready has caught up, and one that serves is enough. A failing replica returns to N-1 and the upgrade stops. On T4 lowering `control.partition` by one replaces the next replica, from the highest ordinal down ([Operating a release](01-deployment-topologies.md#operating-a-release)).
3. **Regional Ruralz Control relays**, Planned (M4: Multi-region), one at a time, after every replica, each ready on 9902 before the next; their Nodes stay on N-1. A relay takes the state of its Clusters from the home Region when it starts, while another relay of its Region serves its Nodes. On T4 each release of relays replaces them by its own `control.partition`, with its `nodes.image.tag` pinned to N-1 ([Operating a release](01-deployment-topologies.md#operating-a-release)).
4. **Finalize.** Once `GET /api/v1/control-store` shows every replica and relay at N and a 24-hour soak (target), an `admin` calls `POST /api/v1/control-store/finalize` or its `ruralz control` verb (step-up; else `RZ-CP-021`), or a configured timed soak finalizes once its healthy time passes ([Finalizing an upgrade](../architecture/04-control-plane-and-gitops.md#finalizing-an-upgrade)); migrations run as log entries and replicas snapshot.
5. **After finalize.** Apply `ruralz-crds.yaml` if it adds a served version ([ADR-0016](../adr/0016-kubernetes-helm-and-crds.md)), and check in `GET /api/v1/sources` that every CRD is `named`, or under Settings, Sources in Ruralz Console that it is Working ([Conversion webhook](../architecture/04-control-plane-and-gitops.md#conversion-webhook)). Pin the CI CLI to N, resume pushes, then upgrade Nodes one Cluster at a time.

Replicas and relays over one minor above the Control Store version, or meeting unknown entries, stop before serving. So does a replica that finds the tables of a PostgreSQL Control Store, Planned (M4: Multi-region), in a version above its own.

```text
Pair                        In policy (N and N-1)
Ruralz Control and Nodes    N-1; N once the Control Store version is N
Replicas and relays         N-1 and N until finalize; N after
ruralz CLI                  N or N-1; ruralz bundle push at the Control Store version
Nodes within one Cluster    any mix of N and N-1, never newer than the Control Store version
```

A replaced replica fails `/readyz` and sends `Reconnect` (`drain`); its Nodes redial as in [handover](#in-place-handover) step 7, staying ready (pack 8.5, [ADR-0007](../adr/0007-control-stream-protocol.md)); Rollouts resume from the persisted plan; ceil(Nodes / 5,000) + 1 replicas (hypothesis) avoid shedding. Each replacement keeps its Nodes counted: their qualification stays per `node.id` in committed state, and the replica loss restarts the 5-minute reconnect grace (target) within which they redial ([Ruralz Control availability](../architecture/11-scalability-and-distributed-state.md#ruralz-control-availability)).

## State Store upgrades

Ruralz never upgrades the State Store; every change runs under [State Store availability](../architecture/11-scalability-and-distributed-state.md#state-store-availability): one deadline per request, then `failureMode`, then no calls once the breaker opens.

| Change | Procedure | Effect on the Cell |
|---|---|---|
| Server patch or minor upgrade | One shard at a time, off peak: upgrade its replica, await near-zero replication lag (target), fail over, upgrade the old primary; only while another replica or the primary's zone is healthy, pausing on a zone incident | `failureMode` about 15 s per failover (hypothesis): Rate Limits fail open, `closed` Token Budgets return 503 `RZ-STS`; scripts reload |
| New deployment, such as an engine change | A new Cell on the new State Store; shift traffic by DNS or balancer weights | Counters start empty: one extra limit per open window (target) |
| Ruralz layout change in a release | Automatic ([State Store layout changes](../engineering/04-release-versioning-and-compatibility.md#state-store-layout-changes)) | None with mixed N-1 and N Nodes; up to 2x for one window after a rollback past lazy migration (hypothesis) |

Planned failovers keep [Scalability's bounds](../architecture/11-scalability-and-distributed-state.md#consistency-and-accuracy-bounds) for replication lag L:

```text
Per Cell        shards × 15 s of failureMode: 4 minutes at 16 shards              (hypothesis)
Rate Limit      L × a key's admitted rate extra; up to requests for a key
                first written within the lag                                     (hypothesis)
Token Budget    overspend up to L × reserved tokens per second per key           (hypothesis)
```

`noeviction` MUST stay set where limit, Quota or Token Budget keys live, persistence SHOULD stay on for windows over one day, and TLS MUST stay on. `ai.semantic-cache` needs vector commands of a server; without them it bypasses under its default `open`, else fails with `RZ-STS-005` (pack 7). Every Node of a Cluster MUST resolve the same State Store ([Cells](../architecture/11-scalability-and-distributed-state.md#cells-and-blast-radius)), so a new `stateStore` value follows the new-Cell row. A rotated `stateStore.url` value of a `file`, `kubernetes` or `vault` secret takes effect at once: the Node opens a new client to the URL it names and moves its calls there ([State client](../architecture/11-scalability-and-distributed-state.md#state-client-and-rz-sts-error-codes)). A value naming another deployment starts on that deployment's empty counters, one extra limit per open window per key (target), and while the Cell's Nodes resolve different deployments each key's limit applies once per deployment, so rotate every Node of the Cell together, as the [State Store rebuild](04-high-availability-and-disaster-recovery.md#state-store-rebuild) runbook does; an `env` value changes only with a Drain and restart.

## apiVersion migrations

A Bundle moves from `ruralz/v1alpha1` to `ruralz/v1beta1` by hub conversion, which MUST yield the same Revision and an empty `ruralz bundle diff` ([Hub-and-spoke conversion](../architecture/02-configuration-model.md#hub-and-spoke-conversion)), so Nodes receive nothing new.

1. **Upgrade** Ruralz Control to a release serving the target apiVersion, finalize, then upgrade the Nodes. Until finalize Ruralz Control builds no source in the new apiVersion (RZ-CFG-007, [Ruralz Control upgrades](../engineering/04-release-versioning-and-compatibility.md#ruralz-control-upgrades)); a new CRD version is served only after it too ([Migration tooling](../engineering/04-release-versioning-and-compatibility.md#migration-tooling)).
2. **Convert.** `ruralz bundle render --api-version ruralz/v1beta1 --output-dir <dir> --environments <file>` converts base resources and overlays together, since an overlay must match its base's apiVersion (RZ-CFG-030), and exits 1 unless every Environment's diff is empty; comments are dropped. `Environment` and `Cluster` files lie outside the Bundle, so the command leaves them as they are. Their fields are the same in both apiVersions: change their `apiVersion` by hand, with the Bundle or apart from it.
3. **Prove.** CI repeats it with `ruralz bundle build` and `ruralz bundle diff` per Environment; merge only on equal digests and empty diffs.

A Bundle MAY mix apiVersions meanwhile; `ruralz/v1alpha1` stays served at least 2 minor releases after its successor (target), warning with RZ-CFG-025, then failing with RZ-CFG-007. The objects of a bound namespace need no migration: each is applied in `ruralz.io/v1beta1` whenever its author likes, and the Revision stays the same ([Kubernetes mapping](../architecture/02-configuration-model.md#kubernetes-mapping)). Adopt a new field only once every target Node serves its schema level ([Version skew](../architecture/02-configuration-model.md#version-skew)): the first N-only field ends binary rollback. Plugin ABI and Control Stream majors overlap 4 minor releases (target).

## Rollback

Every rollback takes three steps or fewer, a chained path being one row (Figure 4).

*Figure 4: choosing a rollback path by what changed.*

```mermaid
flowchart TD
    q1{"What changed?"}
    q2{"Control mode Rollout still active?"}
    q3{"File mode source?"}
    q4{"Revision and Last-Known-Good free of N-only fields?"}
    q5{"Ruralz Control finalized?"}
    q6{"Nodes already on N?"}
    r1["ruralz rollout rollback"]
    r2["Revert Rollout of the replaced Revision"]
    r3["Replace directory or republish the OCI Revision"]
    r4["Handover or image back to N-1"]
    r5["Row: Revision without N-only fields, then handover or image to N-1"]
    r6["Relays, then replicas, back to N-1, one at a time"]
    r8["Row: Revision without N-only fields, then every Node to N-1"]
    r7["Restore: High availability and disaster recovery"]
    q1 -- "a Revision" --> q3
    q3 -- "no" --> q2
    q3 -- "yes" --> r3
    q2 -- "yes" --> r1
    q2 -- "no, complete" --> r2
    q1 -- "the ruralzd binary" --> q4
    q4 -- "yes" --> r4
    q4 -- "no" --> r5
    q1 -- "Ruralz Control" --> q5
    q5 -- "no" --> r6
    q5 -- "yes" --> q6
    q6 -- "yes" --> r8
    r8 --> r7
    q6 -- "no" --> r7
```

| Changed | Step 1 | Step 2 | Step 3 |
|---|---|---|---|
| Revision; Rollout `canary`, `progressing` or `paused` | `ruralz rollout status prod-eu-west` finds the Rollout | `ruralz rollout rollback <rollout-id>` | `ruralz rollout status <rollout-id>` shows `rolled-back` |
| Revision; Rollout `complete` | `ruralz rollout start --cluster prod-eu-west --revision sha256:<previous>` with step-up TOTP | Another `approver` runs `ruralz rollout approve` if held with `RZ-CP-006` | `ruralz rollout status <rollout-id> --wait` reaches `complete` |
| Revision in a watched directory | Replace the directory atomically with the previous `ruralz bundle render --env <env>` output | Check each Node's digest with `ruralz node dump` | None |
| Revision from OCI | `ruralz bundle push --env <env> --oci <reference>` from the previous commit | After one poll interval, check digests | None |
| Binary, in-place | Start the N-1 binary beside the N process: a reverse handover | Confirm `/readyz` and the logged version | None |
| Binary on Kubernetes | Set `nodes.image.tag` to the N-1 `TAG` or `TAG@sha256:<digest>` in the chart values | Watch every Pod replaced and ready | None |
| Binary past the rollback limit | `ruralz rollout start --cluster <name> --revision sha256:<last digest without N-only fields>`, approval included; file mode: that commit's directory or OCI Revision | `ruralz rollout status <rollout-id> --wait` reaches `complete`, promoting Last-Known-Good; file mode: digests match | Reverse handover or N-1 image |
| Ruralz Control before finalize | Return each relay at N, then each N replica, to N-1 one at a time, leadership moved off each replica first; on T4 set `control.image.tag` back to N-1 and leave `control.partition` where it is | Confirm `/readyz` on 9902 and that every replica has caught up, and every relay | None |
| Ruralz Control after finalize, Nodes at N | On the N deployment, steps 1 and 2 of the rollback-limit row, every Cluster | Every Node to N-1 by reverse handover or image | Restore; on Kubernetes first put N-1's `ruralz-crds.yaml` back with `kubectl replace`; relays at N-1, which [join anew](04-high-availability-and-disaster-recovery.md#a-relay-after-a-restore) |

The restore, rule 5 of [Ruralz Control upgrades](../engineering/04-release-versioning-and-compatibility.md#ruralz-control-upgrades), loses later writes and detaches Nodes until a revocation list arrives; the 24-hour soak (target) avoids it. Once Nodes run N, rule 6 orders the Rollout and handover steps here before [its restore runbook](04-high-availability-and-disaster-recovery.md), so no Node outruns the restored Control Store version or boots N-only fields.

## Verification runbook

Commands and milestones: [CLI and API surface](../reference/01-cli-and-api-surface.md); metrics: [Observability](../architecture/10-observability.md).

| When | Check | Pass |
|---|---|---|
| Before a Ruralz Control upgrade | `ruralz version` (the CLI only); `ruralz node list --cluster <name>`, which shows each Node's version from the `binaryVersion` of its `Hello`; `ruralz control backup --output-file <file> --revocation-list-file <file>` | CLI at N or N-1; every Node at N-1; digests equal the promoted digest; backup off the replicas; pushes paused |
| Before a Node upgrade, after finalize | `ruralz node list --cluster <name>`; versions as above | Every Node at N-1 or N; digests equal the promoted digest |
| Before | `terminationGracePeriodSeconds` or `TimeoutStopSec`; balancer probe interval times unhealthy threshold | 45 s and 40 s; detection within 5 s (target) |
| During a Hot Reload or Rollout | `ruralz rollout status <cluster> --wait`; `ruralz_config_activation_duration_seconds` | No deterministic NACK; each activation within the 60 s compile deadline (target) |
| During a handover or Drain | Balancer view of `/readyz`; 5xx, `RZ-RT-014` and `RZ-RT-016` counts; the old process's exit log | 200 throughout a handover; no connection left at the deadline |
| During any upgrade (Ruralz Control count: next row) | `ruralz_control_cluster_nodes`; `ruralz_node_degraded_info{reason="state_store_breaker_open"}` | No breaker opens; handovers: count unchanged; paced restarts of derived-ceiling Clusters: count drops at most 10% (target); declared ceilings: count ungated, first-seen GCRA calls within Scalability's per-Cell budget (target) |
| During a Ruralz Control upgrade | `/readyz` on 9902; `ruralz_control_connected_nodes`; `ruralz_control_cluster_nodes`; with regional relays, Planned (M4: Multi-region), `ruralz_control_feed_silent_relays` | Every Node reconnected within the 5-minute reconnect grace (target), none shed; count unchanged; no relay silent |
| After | `ruralz node list`; `ruralz_control_drift_nodes`; `ruralz_node_degraded_info` | No Drift and no new degraded reason |

## Open questions

| ID | Question | Options | Owner | Blocking? |
|---|---|---|---|---|
| OQ-zero-downtime-upgrades-and-hot-reload-8 | Should Drain send WebSocket close 1012 Service Restart instead of 1001? | (a) 1001 everywhere (current, as Multi-protocol); (b) 1012 on Drain, 1001 on snapshot retirement | multi-protocol | No |
| OQ-zero-downtime-upgrades-and-hot-reload-10 | Should closing-snapshot stream ends spread over the 10 s jitter window (target)? | (a) Spread (proposed); (b) At once (current) | data-plane | No |
| OQ-zero-downtime-upgrades-and-hot-reload-12 | Should a handover that arrives after a successor took the lock, before its loop ran the Last-Known-Good write it owes, wait for that write? | (a) No: the holder is refused with `older_candidate` (current); (b) `Hold` runs or waits for the owed write first, so the handover goes on | zero-downtime-upgrades-and-hot-reload | No |
