---
id: ADR-0015
title: "Zero-downtime upgrades: SO_REUSEPORT, drain and readiness gating, no socket passing"
status: accepted
---

# ADR-0015: Zero-downtime upgrades: SO_REUSEPORT, drain and readiness gating, no socket passing

## Context and problem statement

A Zero-Downtime Upgrade replaces the `ruralzd` binary on a Node without refusing connections or failing requests. `ruralzd` listens by default on 8080, 8443 (TCP, plus UDP for HTTP/3, Planned (M3: HTTP/3)) and admin port 9901 (foundation pack section 8.4), holds a Control Stream for its `node.id` and writes Last-Known-Good under `${RURALZ_DATA_DIR}` (pack 8.2, 8.11). Balancers probe `/readyz`, which fails during a Drain (pack 8.5).

How does a new process take over listeners, readiness and identity across N-1 and N, keeping Nodes disposable (P4) and handovers measurable (P10) ([Vision](../vision/01-vision-and-positioning.md#principles))?

## Decision drivers

- **No refused connections**: new TCP connections always reach a listening socket, and probes see `/readyz` 200 throughout a handover.
- **Independent processes**: no descriptors, counters or in-memory state cross between binaries, only the kernel, a file lock and a version-marked readiness and usage message ([Versioned surface](../engineering/04-release-versioning-and-compatibility.md#versioned-surfaces)), keeping skew within N-1 ([version skew](../engineering/04-release-versioning-and-compatibility.md#control-plane-and-data-plane-version-skew)).
- **Bounded Drain**: every long-lived connection gets a going-away signal and all work ends within a fixed bound.
- **Safe refusal**: a new process failing verification or the gate exits holding no listening socket; the old one keeps serving.
- **Static binaries**: only `golang.org/x/sys/unix` and the standard library, with `CGO_ENABLED=0` ([ADR-0001](0001-implementation-language-go.md)).

## Considered options

1. **`SO_REUSEPORT` with CBPF steering, Drain and readiness gating**: the new process binds the same ports, allowed when both share the effective user ID ([source](https://man7.org/linux/man-pages/man7/socket.7.html)), and reports ready; the old one then steers new connections to it and Drains.
2. **Listener socket passing** over a Unix socket: the old process hands its listening descriptors to the new one with `SCM_RIGHTS` ([source](https://man7.org/linux/man-pages/man7/unix.7.html)), optionally with counters, or starts the new process as a child that inherits them.
3. **Plain `SO_REUSEPORT` without steering**: close the old listeners once the new process is ready.
4. **Drain and restart only**: stop the old process, then start the new one, while balancers move traffic to other Nodes.

## Decision outcome

Chosen option: "`SO_REUSEPORT` with CBPF steering, Drain and readiness gating", because it is the only option that keeps the two binaries independent, with no cross-version descriptor protocol, while refusing no new connection when `net.ipv4.tcp_migrate_req=1` (ZG-3). Listener socket passing matches it on refusals but needs a descriptor protocol across N-1 and N. It survives the new process's refusal or crash before the holder closes its listeners, and the holder's crash during the gate, after which the new process takes the lock and listens. It matches pack section 7's Upgrades row, the [System overview handover rules](../architecture/01-system-overview.md#hot-reload-rollout-and-zero-downtime-upgrade) and the owning document's [Binary upgrades](../operations/02-zero-downtime-upgrades-and-hot-reload.md#binary-upgrades). Listener socket passing is Not planned for the first release line.

| Rule | Decision | Planned |
|---|---|---|
| Pinning | At startup and after every bind, the lock holder attaches to each reuseport group (TCP listeners, 9901, UDP 8443) an `SO_ATTACH_REUSEPORT_CBPF` program returning its own socket's index: a bound, unaccepted socket gets nothing until the swap. A lock holder that is not a handover successor first probe-binds each port it does not serve yet without `SO_REUSEPORT`, so a port another process listens on, such as a `ruralzd` with another `RURALZ_DATA_DIR`, refuses the boot (exit 1) or the Revision (RZ-CFG-039) instead of joining its group | |
| Bind, not listen | Same `RURALZ_CONFIG`, `RURALZ_DATA_DIR` and effective user ID; the new process passes the holder's active Revision through the full validation gate without boot wait, then binds every `listeners` `port` and `admin.port` with `SO_REUSEPORT` but does not listen. UDP has no such step: a socket joins its group as it binds, among sockets the holder may still add and close. So of the UDP port of an `http3` listener the new process first only checks that it may bind it, and binds it for good, pinned like the TCP ports, once accepted | |
| Readiness gating | Over an owner-only Unix socket under `${RURALZ_DATA_DIR}` the new process sends version, format markers and active digest; the holder has a newer candidate reloaded and reported again, refusing an unknown marker or older candidate. Unaccepted 60 s (target) after its start, the new process exits; if the holder exits first, the new process takes the lock and listens | |
| Steering | Accepted, the new process listens, still pinned; the holder swaps each program to the new sockets, 9901 included, accepts through a 3 s linger (target), then closes its listeners. A new process that sends no `listening` within 10 s (target) of acceptance, or whose socket closes first, aborts the handover; one lost during the linger makes the holder re-pin each group to its own sockets, skip its Drain and keep serving | |
| Readiness move | During the linger the holder closes idle admin connections and answers in-flight admin requests with `Connection: close`, so keep-alive health checkers reconnect to the new process and no probe sees the Drain's 503 | |
| `net.ipv4.tcp_migrate_req` | Complements steering: handover hosts SHOULD set it, so closing migrates queued and in-progress handshakes | |
| Shared Node-wide ceilings | The old process reports connections, in-flight units, buffered bytes, Plugin memory and RSS at acceptance and each second (target), each time first closing idle Plugin instances whose memory the new one may need ([In-place handover](../operations/02-zero-downtime-upgrades-and-hot-reload.md#in-place-handover)); the new one admits each ceiling minus that usage, under a soft memory limit (`debug.SetMemoryLimit`) of 90% of its cgroup's `memory.max` minus the old RSS (target), or `GOMEMLIMIT` minus the old RSS without a cgroup limit, restored once the old process is gone | |
| Identity | At Drain start the old process sends a last `Heartbeat` with `draining`, closes its Control Stream and releases the file lock; the new one takes it, alone writes Last-Known-Good and, in Control mode, dials 8091 while ready, where its stream supersedes any the old process left ([ADR-0007](0007-control-stream-protocol.md)) | |
| Drain | `/readyz` 503, stop accepting, then the K = 8 server shards (target) of each client listener shut down one at a time across the 10 s window, each sending GOAWAY on its HTTP/2 and HTTP/3 connections, closing its idle HTTP/1.1 ones and giving its busy ones `Connection: close` on their next response, with jittered WebSocket 1001 and SSE ends. After SIGTERM: deadline 20 s after stop-accepting, exit within 30 s (target). After a handover: Drain from the linger's end, no accept window, deadline 20 s later, 23 s after steering (target) ([Drain timeline defaults](../operations/02-zero-downtime-upgrades-and-hot-reload.md#drain-timeline-defaults)) | HTTP/3 Planned (M3: HTTP/3); SSE Planned (M3: AI gateway); WebSocket Planned (M3: WebSocket and SSE) |
| QUIC | In-flight QUIC connections on UDP 8443 are lost and reconnect (OQ-system-overview-18). The kernel gives their packets to the new process from the steering on, so the holder sends each a GOAWAY as it steers and closes it with `H3_NO_ERROR` at the linger's end, whether it runs a request or not. A Drain without a handover keeps the UDP socket for the connections it has ([Sources, Last-Known-Good and Drain](../architecture/03-data-plane.md#sources-last-known-good-and-drain)) | Planned (M3: HTTP/3) |
| Kubernetes (T4) | preStop, Drain and a new Pod replace each Pod, `terminationGracePeriodSeconds` 45 s (target); the Cluster keeps serving, but this is no per-Node Zero-Downtime Upgrade | |

*Figure 1: the pinned, gated handover and the old process's Drain.*

```mermaid
sequenceDiagram
    participant Old as Old ruralzd, lock holder
    participant K as Kernel reuseport group
    participant New as New ruralzd
    participant CT as Ruralz Control
    Old->>K: CBPF programs pin each group to the holder's sockets
    New->>New: verify and compile the holder's active Revision
    New->>K: bind with SO_REUSEPORT, no listen
    New->>Old: ready message over the Unix socket
    alt refused or 60 s timeout
        Old-->>New: refused, New exits
    else accepted
        Old-->>New: accepted, with usage reports each second
        New->>K: listen, still pinned to Old
        Old->>K: swap CBPF programs to the new sockets
        Old->>Old: close idle admin connections, Connection close on admin responses
        Old->>K: close listeners after the 3 s linger
        Old->>CT: last Heartbeat with draining, stream closed
        Old-->>New: file lock released
        New->>CT: dial 8091, superseding any old stream
        Old->>Old: Drain from the linger's end, GOAWAY, exit by the deadline
    end
```

### Consequences

- Good, because a refused new process, or one crashing before the holder closes its listeners, leaves the holder serving, and an N-1 binary beside N is a reverse handover (binary rollback).
- Good, because the new process's Control Stream takes the place of the old one at once, so a handover lowers no `clusterNodeCount` and raises no derived per-Node ceiling; only restarts that outlast three heartbeats (target) need pacing ([Node count during upgrades](../operations/02-zero-downtime-upgrades-and-hot-reload.md#node-count-during-upgrades)).
- Bad, because without `tcp_migrate_req` (Linux 5.14+, per network namespace) a handshake needing a second SYN-ACK retransmission can be reset (hypothesis).
- Bad, because a new process crashing after the holder closes its listeners leaves the Node refusing connections until restarted, a Drain and restart.
- Bad, because Node-local state such as token buckets restarts, admitting at most one extra ceiling per key (target) ([Stateless data plane](../architecture/11-scalability-and-distributed-state.md#stateless-data-plane)).
- Bad, because the overlap needs about 0.6 GiB plus snapshots free (hypothesis) and State Store client limits covering both processes.
- Bad, because WebSocket, SSE and QUIC connections never migrate: WebSocket and SSE clients reconnect over a 10 s jitter window (target), QUIC ones all at the steering.
- Bad, because the in-place path is Linux-only and needs process-manager support such as a systemd unit.

### Confirmation

- **Handover tests**: unit tests of `internal/gateway/handover` run whole handovers between two processes' real listeners, admin ports, Drains and locks: no new connection reaches the new process before steering, the holder stops accepting at the linger's end and its Drain releases the lock to the new process, and a new process lost during the linger leaves the holder re-pinned and serving; the holder refuses `unknown_marker`, `older_candidate`, `draining` and `busy`, and closes a connection that sends no acceptable ready message within the gate timeout ([Unit and property tests](../engineering/03-testing-and-quality-strategy.md#unit-and-property-tests)).
- **Drain conformance case**: in the protocol suite, after a stop signal each server shard sends one GOAWAY on each of its HTTP/2 and, Planned (M3: HTTP/3), HTTP/3 connections within the jitter window, closes its idle HTTP/1.1 connections and gives a busy one `Connection: close`, the streams in flight complete, and the Node exits 0 ([Conformance suites](../engineering/03-testing-and-quality-strategy.md#conformance-suites)).
- **HTTP/3 handover case**, Planned (M3: HTTP/3): in the same suite, a QUIC connection gets GOAWAY as the new process takes its port and `H3_NO_ERROR` at the linger's end, and a new one reaches the new process, which serves it once the old one has exited.
- **Amendment trigger**: a pull request passing listening descriptors between processes (such as `unix.UnixRights`) or closing a listener before steering MUST amend this ADR.

## Pros and cons of the options

### SO_REUSEPORT with CBPF steering, Drain and readiness gating

- Good, because the kernel always has an accepting socket, and `Server.Shutdown` plus Ruralz tracking of hijacked connections covers the Drain ([source](https://pkg.go.dev/net/http#Server.Shutdown)).
- Bad, because pinning, steering, the linger and lock handoff are Ruralz code, where a mistake resets connections.

### Listener socket passing

- Good, because the listening socket and its accept queue never close, so no connection waits in a queue that disappears.
- Bad, because both binaries must speak a descriptor protocol across N-1 and N, and a per-worker `SO_REUSEPORT` handover can drop queued connections when the new process runs fewer workers.

### Plain SO_REUSEPORT without steering

- Good, because it is simplest, needing no CBPF program.
- Bad, because closing the old listeners resets connections still queued in their accept queues, so every reload fails a small share of connections.

### Drain and restart only

- Good, because it needs no overlap and fits Kubernetes, where preStop runs before SIGTERM within the grace period ([source](https://kubernetes.io/docs/concepts/containers/container-lifecycle-hooks/)).
- Bad, because the Node serves nothing between exit and ready, and correctness depends on balancers noticing the failed `/readyz` in time.

## More information

- Owning document: [Zero-downtime upgrades and hot reload](../operations/02-zero-downtime-upgrades-and-hot-reload.md#in-place-handover), which owns the handover steps, Drain timeline, long-lived connections and rollback. See also [foundation pack section 7](../_meta/foundation-pack.md#7-technology-decisions-fixed-details-in-docsengineering01-tech-stack-and-librariesmd-and-adrs) and [SO_REUSEPORT and listeners](../architecture/11-scalability-and-distributed-state.md#so_reuseport-and-listeners), which rules out `SO_REUSEPORT` for scaling.
- Related decisions: [ADR-0007](0007-control-stream-protocol.md) (Control Stream reconnect), [ADR-0009](0009-http-stack-net-http-quic-go.md) (`net/http` GOAWAY and QUIC loss) and [ADR-0016](0016-kubernetes-helm-and-crds.md) (Kubernetes packaging).
- Revisit when QUIC connection-ID steering is feasible (OQ-system-overview-18) or a measured handover failure rate justifies socket passing.
