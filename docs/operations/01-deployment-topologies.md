# Deployment Topologies

## Summary

This document fixes where Ruralz runs: ten topologies with ports, bootstrap, starting sizes and three reference architectures, and ADR-0016's Kubernetes stance: a Helm chart and mirrored CRDs, Planned (M2), Gateway API conformance deferred.

## Scope and non-goals

In scope: the sections below and [ADR-0016](../adr/0016-kubernetes-helm-and-crds.md). "Pack 8.4" names a section of the [foundation pack](../_meta/foundation-pack.md).

Non-goals: kinds and fields ([Configuration model](../architecture/02-configuration-model.md)); control-plane internals ([Control plane and GitOps](../architecture/04-control-plane-and-gitops.md)); per-Node limits ([Data plane](../architecture/03-data-plane.md#bounded-resources), [Scalability](../architecture/11-scalability-and-distributed-state.md#per-node-limits)); sizing formulas ([Capacity planning](03-capacity-planning.md)); upgrades ([Zero-downtime upgrades](02-zero-downtime-upgrades-and-hot-reload.md)); runbooks ([HA and DR](04-high-availability-and-disaster-recovery.md)); and Ruralz Cloud beyond T10.

## Topology catalog

A Node runs in one mode, chosen at boot, never merging sources ([System overview](../architecture/01-system-overview.md#deployment-modes)). File mode watches a source Bundle directory or a rendered one-file Bundle ([Rendered Bundle](../architecture/02-configuration-model.md#rendered-bundle)), or pulls a signed OCI Revision by digest, Planned (M2), without Ruralz Control (P2); Control mode enrolls and receives Rollouts over the Control Stream it dials on 8091, Planned (M2) ([ADR-0007](../adr/0007-control-stream-protocol.md)).

Ruralz Gateway is stateless (P4): a Node persists only identity, Last-Known-Good and caches under `${RURALZ_DATA_DIR}` (pack 8.11), which a reschedulable Node MUST keep on persistent storage (OQ-scalability-and-distributed-state-7).

| Topology | When to use | Components | Failure domain | Configuration delivery | Scaling | Planned |
|---|---|---|---|---|---|---|
| T1 Development single binary | Authoring, Plugin work, CI | `ruralz dev run`, bound to loopback; `memory` State Store, which `--memory-state-store` forces on a Bundle that names another | The workstation | CLI render, Hot Reload | One Node | |
| T2 File mode | One team; no canary or audit | Nodes, L4 load balancer, `redis` State Store, CI, OCI registry | All Nodes reading one source | Rendered directory, or signed Revision by digest | Nodes to Cell ceilings, then Cells; declared per-Node ceilings bound fail-open | Planned (M2) OCI pull |
| T3 Cluster with Ruralz Control | Several authors, audit, canaries | Nodes, three `ruralz-control` replicas, State Store, Git | One Cluster per Rollout, stopped at canary | Rollout with ACK/NACK | Nodes by token; replicas by streams | Planned (M2) |
| T4 Kubernetes (Helm, HPA, CRDs) | Kubernetes operators | Helm chart, CRDs, StatefulSets | As T2 or T3, across zones | As T2 or T3; CRDs via Ruralz Control | HorizontalPodAutoscaler | Planned (M2) |
| T5 VM with systemd | No Kubernetes | systemd services, L4 load balancer | One VM per Node | As T2 or T3 | Add VMs; in-place Zero-Downtime Upgrade ([ADR-0015](../adr/0015-zero-downtime-upgrades-so-reuseport.md)) | Planned (M2) Control mode |
| T6 Edge | Many small sites, intermittent links | Few Nodes and a State Store per site | One site | Mirror pull (default), or mostly detached Control mode | One Cluster per site | Planned (M2) |
| T7 Per-team | Own blast radius or pace per team | A Bundle and Clusters per team | One team's Clusters | As T2 or T3 | Clusters per team; voters too with a Ruralz Control each | Planned (M2) |
| T8 Multi-cluster | Staging and production, or several Cells | One Ruralz Control; Clusters in Environments | One Cluster, one Cell | Commit promotion | Clusters, then Cells, to 10,000 Nodes per Ruralz Control (target) | Planned (M2) |
| T9 Multi-region with Cells | Latency, residency, Region failure | Cells per Region, home-Region voters, relays | One Cell; home Region loss stops changes | One Revision per Environment everywhere | Cells per Region; R / (R − 1) pre-provisioning | Planned (M4) |
| T10 Hybrid: managed Ruralz Control with self-hosted Nodes | Ruralz Control operated for you | Managed `ruralz-control` per customer; self-hosted Nodes and State Store | Management: one customer; traffic: each Cell | Outbound Control Stream | As T3 | Planned (M2) topology; Ruralz Cloud has no milestone |

*Figure 1: choosing a topology.*

```mermaid
flowchart TD
    q1{"Production traffic?"}
    t1["T1 Development single binary"]
    q2{"Several authors, audit or canaries needed?"}
    t2["T2 File mode: directory or OCI pull"]
    q3{"Who operates Ruralz Control?"}
    t10["T10 Hybrid: managed Ruralz Control"]
    q4{"More than one Region?"}
    t9["T9 Multi-region with Cells, Planned (M4)"]
    q5{"Separate blast radius per team or Environment?"}
    t78["T7 Per-team or T8 Multi-cluster"]
    t3["T3 Cluster with Ruralz Control"]
    plat["Platform: T4 Kubernetes, T5 VMs with systemd, T6 edge sites"]
    q1 -- "no" --> t1
    q1 -- "yes" --> q2
    q2 -- "no" --> t2
    q2 -- "yes" --> q3
    q3 -- "a managed service" --> t10
    q3 -- "our own team" --> q4
    q4 -- "yes" --> t9
    q4 -- "no" --> q5
    q5 -- "yes" --> t78
    q5 -- "no" --> t3
    t2 -.-> plat
    t3 -.-> plat
```

### T1 and T2: development and file mode

`ruralz dev run` runs a local `ruralzd` on a private rendered copy of the source Bundle ([CLI](../reference/01-cli-and-api-surface.md#local-ruralzd-launched-by-the-cli)); macOS `ruralzd` is development-only, and Windows has none.

File-mode `ruralzd` applies no overlay, so every watched directory SHOULD hold the same `ruralz bundle render --env <env>` output, trusting the filesystem. OCI Revisions are Sigstore-signed by `ruralz bundle push --oci`, verified by each Node, `enforce` by default ([ADR-0017](../adr/0017-artifact-signing.md), pack 8.14). `RURALZ_CONFIG` with an `oci://` scheme selects OCI file mode and names the reference, a tag or an `@sha256:` digest ([Node process configuration](../architecture/04-control-plane-and-gitops.md#node-process-configuration)).

A Node polls a tag every `RURALZ_OCI_POLL_INTERVAL`, a process setting: a duration from 10 s to 1 h, default 60 s (target), each wait drawn uniformly from half to one and a half intervals. After a failed poll, waits follow full-jitter backoff from one interval, doubling to ten intervals (target). A digest reference is fetched until it activates, then never polled. As a registry serves N / interval polls plus one pull per Node per digest (hypothesis), a local mirror SHOULD serve above 100 Nodes per Region or site (hypothesis).

*Figure 2: T1 and a CI-fed T2 Cluster.*

```mermaid
flowchart LR
    subgraph dev["T1: developer workstation"]
        src["Bundle source directory"]
        cli["ruralz dev run"]
        tmp["Rendered Bundle in a private directory"]
        n0["Node: ruralzd with memory State Store"]
        tester["curl or ruralz test run"]
    end
    subgraph ci["CI"]
        git["Git repository"]
        build["ruralz bundle validate, build and push --oci, each with --env and --environments"]
    end
    oci["OCI registry or regional mirror: signed Revisions"]
    subgraph fm["T2: file-mode Cluster in one Cell"]
        lb["L4 load balancer: 8080, 8443"]
        n1["Node 1: ruralzd"]
        n2["Node 2: ruralzd"]
        ss["State Store: redis"]
        dir["Alternative: rendered Bundle directory replaced atomically"]
    end
    src --> cli
    cli -->|"render, atomic rename"| tmp
    n0 -.->|"watch, Hot Reload"| tmp
    tester -->|"8080"| n0
    git --> build
    build -->|"Sigstore signature as OCI referrer"| oci
    n1 -.->|"jittered poll, pull by digest, verify"| oci
    n2 -.->|"jittered poll, pull by digest, verify"| oci
    n1 -.-> dir
    lb --> n1
    lb --> n2
    n1 --> ss
    n2 --> ss
```

### T3: Cluster of Nodes managed by Ruralz Control

Three `ruralz-control` replicas, or five (Sizing defaults), form the Raft Control Store on 8092 ([ADR-0006](../adr/0006-control-store-raft-boltdb.md)); all serve 8090 and 8091, only the leader watching Git, signing, enrolling and running Rollouts ([Replica roles](../architecture/04-control-plane-and-gitops.md#replica-roles)). In an outage (P3) Nodes keep serving, restarted ones boot Last-Known-Good within 5 s (target), and new ones stay not ready: Clusters SHOULD keep 30% headroom above peak (target) ([Ruralz Control availability](../architecture/11-scalability-and-distributed-state.md#ruralz-control-availability)).

*Figure 3: T3; dashed edges are off the request path.*

```mermaid
flowchart LR
    clients["API clients and AI agents"]
    ops["Operators and CI"]
    git["Git repository: Bundle and control directory"]
    oci["OCI registry: Plugin artifacts"]
    subgraph ctl["Ruralz Control: three replicas in one Region"]
        r1["Replica 1: Raft leader"]
        r2["Replica 2: follower"]
        r3["Replica 3: follower"]
    end
    subgraph cell["Cell: Cluster prod-eu-west"]
        lb["L4 load balancer: 8080, 8443"]
        n1["Node: ruralzd"]
        n2["Node: ruralzd"]
        n3["Node: ruralzd"]
        ss["State Store: primary and replica across zones"]
    end
    up["Upstreams"]
    clients --> lb
    lb --> n1
    lb --> n2
    lb --> n3
    n1 --> ss
    n2 --> ss
    n3 --> ss
    n1 --> up
    n2 --> up
    n3 --> up
    n1 -.->|"Control Stream, Node dials 8091"| r1
    n2 -.->|"Control Stream 8091"| r2
    n3 -.->|"Control Stream 8091"| r3
    r1 -.->|"Raft replication 8092"| r2
    r1 -.->|"Raft replication 8092"| r3
    r1 -.->|"read Git objects"| git
    r1 -.->|"online Plugin check, relay pulls by digest"| oci
    n1 -.->|"Plugins by digest through the relay"| r1
    ops -.->|"8090 REST API and Ruralz Console"| r1
```

### T4: Kubernetes with Helm, HPA and CRDs

Per [ADR-0016](../adr/0016-kubernetes-helm-and-crds.md), the Helm chart `oci://ghcr.io/ravindu-rev/charts/ruralz` and CRDs mirroring the ten kinds are Planned (M2), applied in [Release artifacts](../engineering/04-release-versioning-and-compatibility.md#release-artifacts) order; Gateway API conformance is deferred beyond M5, an adapter needing no kind change (OQ-vision-and-positioning-4). CRD `ruralz.io/v1alpha1` differs from Bundle `ruralz/v1alpha1` only in group ([Kubernetes mapping](../architecture/02-configuration-model.md#kubernetes-mapping)).

| Chart object | Rule |
|---|---|
| Values | `values.schema.json` holds the JSON Schema of every value, which Helm checks at install, upgrade, lint and template ([source](https://helm.sh/docs/topics/charts/#schema-files)), as two maps closed to unknown keys. `control`: `enabled`, `replicas`, `image.tag`, `persistence.size`, `partition` and `config`, the [process configuration](../architecture/04-control-plane-and-gitops.md#process-configuration) file, which holds the CRD bindings. `nodes`: `config`, the Node's `RURALZ_CONFIG`, whose scheme selects the mode; `image.tag`; `persistence.size`; `autoscaling`, whose `minReplicas`, `maxReplicas`, `metrics` and `behavior` pass to the HorizontalPodAutoscaler; and `rbac.discoveryNamespaces` |
| `ruralz-control` StatefulSet | Three pods with volumes; `RollingUpdate` with a `partition`, the `control.partition` value, lowered one ordinal at a time from the highest, so only pods at or above it update ([source](https://kubernetes.io/docs/concepts/workloads/controllers/statefulset/#partitions)). Each step first moves leadership off the pod it replaces (SIGTERM transfer or `POST /api/v1/replicas/{serverId}/transfer`) and ends once the new pod is ready on 9902 and caught up in Raft. A pod with a peer certificate runs `serve`. On an empty volume only ordinal 0 at first install (no marker ConfigMap, no peer on headless 8092) runs `serve`; any other pod waits not ready for a join token, from the bootstrap Job at install, else from the replacement Job, then runs `join` |
| Bootstrap Secret and Job | The chart generates a one-time bootstrap credential Secret, imported as process configuration (`bootstrap.adminCredentialFile`) by ordinal 0's first `serve`; the bootstrap Job uses it to mint join tokens at `/api/v1/replicas` into Secrets ordinals 1 and 2 mount, writes the ConfigMap `<release>-enrollment-pins`, keys `serverCaSha256` and `trustRootSha256`, with the fingerprints of the 8091 server CA and the trust root it reads through the REST call of `ruralz node token`, which Node pods project beside their service account token ([Enrollment per topology](#enrollment-per-topology)), then writes the marker; the credential expires per Control plane's [Bootstrap credential](../architecture/04-control-plane-and-gitops.md#bootstrap-credential) |
| Replacement Job | A CronJob runs it every minute (target), a no-op unless a `ruralz-control` pod waits on an empty volume after install. Its standing credential, in a Secret only it mounts, is an API token an `admin` issues under Access, without expiry, whose scope admits only `GET /api/v1/trust`, `POST /api/v1/replicas` and `DELETE /api/v1/replicas/{serverId}` for the voter advertising a waiting pod's address, standing in for step-up on the two replica calls. Each run also rewrites the `<release>-enrollment-pins` ConfigMap whenever the fingerprints `GET /api/v1/trust` reports differ from it, as after a rebuild. For a waiting pod, the Job removes that ordinal's old voter with `DELETE /api/v1/replicas/{serverId}`, refused with `RZ-CP-019` for the leader or without a majority, then mints a join token at `POST /api/v1/replicas` into the Secret the pod mounts; Ruralz Control audits each call |
| `ruralz-control` Services | 8090 behind a load balancer or Ingress; 8091 as L4 passthrough for mTLS; headless 8092; the conversion webhook (port: OQ-deployment-topologies-13, `caBundle` from the server CA) only from `ruralz.io/v1beta1`, Planned (M3), as `conversion.strategy: None` needs none |
| Node StatefulSet | `podManagementPolicy: Parallel`, so a not-ready pod blocks none; `RollingUpdate`, `maxUnavailable` matching the PodDisruptionBudget; a persistent `${RURALZ_DATA_DIR}` volume; in Control mode, a projected volume holding the service account token to enroll with, which `RURALZ_ENROLLMENT_TOKEN_FILE` names, and the bootstrap Job's fingerprint ConfigMap ([Enrollment per topology](#enrollment-per-topology)) |
| Zone loss | Pods on unreachable nodes count until force-deleted or their nodes removed (`node.kubernetes.io/out-of-service` taint), their zonal volumes stuck; HPA reads them as idle on scale-up (below). The [stranded pod runbook](04-high-availability-and-disaster-recovery.md#stranded-pods-on-kubernetes) force-deletes them and releases their volumes; a Node replacement on a new volume enrolls with its projected token, and a `ruralz-control` one joins through the replacement Job |
| Zone spread | `topologySpreadConstraints` on the zone label, `maxSkew: 1`, `whenUnsatisfiable: DoNotSchedule` |
| Node Service | LoadBalancer for TCP 8080 and 8443; UDP 8443 (`http3: true`, Planned (M3)) needs a UDP balancer |
| Probes | `/readyz` and `/healthz` on 9901, or 9902 for `ruralz-control` |
| HorizontalPodAutoscaler | [Autoscaling signals](../architecture/11-scalability-and-distributed-state.md#autoscaling-signals) at their thresholds (target): CPU as a Resource metric, the rest as adapter Pods metrics, connections at 10,000 (target). `behavior.scaleDown` removes at most one zone's share per stabilized period (target); half-threshold scale-in is OQ-deployment-topologies-14. `minReplicas` holds the headroom and, without an adapter, peak connections / threshold; State Store shards bound `maxReplicas` ([Sizing defaults](#sizing-defaults)). As the Node count lags ([Warm-up](../architecture/11-scalability-and-distributed-state.md#warm-up)), Control-mode Clusters SHOULD declare per-Node ceilings c, below |
| PodDisruptionBudgets | One `ruralz-control` pod; for Nodes, one zone's share at minimum scale (target) |
| Termination | `terminationGracePeriodSeconds` per the [Drain timeline](02-zero-downtime-upgrades-and-hot-reload.md#drain-timeline-defaults) |
| RBAC | Nodes: `get` and `watch` on own-namespace Secrets, only for `provider: kubernetes`; `list` and `watch` on `endpointslices.discovery.k8s.io` via a Role per Upstream namespace `nodes.rbac.discoveryNamespaces` names. `ruralz-control`: `list` and `watch` on `ruralz.io` CRDs in bound namespaces, reads of cluster-scoped `Environment` and `Cluster` CRDs, cluster-scoped CRD status updates, and reads of the service account issuer's discovery document and keys, which a default binding grants every service account ([source](https://kubernetes.io/docs/tasks/configure-pod-container/configure-service-account/#service-account-issuer-discovery)). Bootstrap Job, in its namespace: `get` on the bootstrap Secret, `create` on token Secrets, the fingerprint ConfigMap and the marker. Replacement Job, in its namespace: `get` on its credential Secret, `list` on pods, `create` and `update` on token Secrets, `update` on the `<release>-enrollment-pins` ConfigMap. None reads Secrets cluster-wide |

Declared ceilings bind healthy admission too (pack 8.8): pick c per limit between the bounds below, at least one token per window, and declare `requests` / `maxReplicas` only where that under-admission is acceptable, else narrow the HPA range to `minReplicas` / `maxReplicas` ≥ 0.5. A declared cap on the derived ceiling: OQ-deployment-topologies-22.

```text
Healthy Cell              each request first takes a local token at c: admits ≤ min(requests, N_serving × c)
                          per window; a client pinned to one Node gets c                                (target)
c = requests / N_max      fail-open ≤ requests; healthy ≥ N_min / N_max × requests, 20% at 6 of 30   (target)
c = 2 × requests / N_min  healthy exact; fail-open ≤ 2 × N_max / N_min × requests, 10 × at 6 of 30   (target)
Zone loss, 2 of 6 pods    4 survivors at x% CPU; HPA ratio 4x / (6 × 53%) > 1.1 only once x > 87.5%   (hypothesis)
```

Once a second version is served, Planned (M3), non-storage-version CRD reads fail while every `ruralz-control` replica is down ([Migration tooling](../engineering/04-release-versioning-and-compatibility.md#migration-tooling)).

The chart deploys both Ruralz Control, as the StatefulSet above, and Nodes, with separate image tags and two upgrades, Ruralz Control first ([Upgrade order](../engineering/04-release-versioning-and-compatibility.md#upgrade-order)); its replicas roll one at a time through the partition, each step gated on leadership transfer and readiness. `ruralzd` never reads CRDs; without Ruralz Control, Nodes use T2. CRD kinds keep the Bundle kind names and join category `ruralz`, with short names `rz` plus the lower-case kind (`rzroute`, `rzaimodel`), except `rzgw` and `rzenv`.

Each Environment, whose Clusters share one Revision, has one primary source from [process configuration](../architecture/04-control-plane-and-gitops.md#process-configuration): a Bundle path in Git, or one bound namespace whose CRD objects are assembled into a Bundle; `ruralz bundle push` is an audited Drift exception ([other sources](../architecture/04-control-plane-and-gitops.md#ruralz-console-write-back-and-other-sources)). A namespace source is a normal source: each quiet object set builds the Environment's Revision, recorded with the object set's digest where a Git source records a commit, and promotes through `promotion.from` and `requireApproval` with the same gates and audit as a commit, so it never shows as Git divergence Drift.

*Figure 4: T4 in Control mode.*

```mermaid
flowchart TB
    helm["Helm chart: oci://ghcr.io/ravindu-rev/charts/ruralz"]
    crds["ruralz-crds.yaml: CRDs ruralz.io/v1alpha1"]
    k8s["Kubernetes API"]
    git["Git repository"]
    clients["API clients"]
    subgraph sys["Namespace for Ruralz"]
        c0["ruralz-control ordinal 0: serve on an empty Control Store at first install only"]
        cn["ruralz-control ordinals 1 and 2: join while no peer certificate, then serve"]
        bsec["Bootstrap Secret: one-time credential generated by the chart"]
        job["Bootstrap Job: join tokens, fingerprint ConfigMap, then install marker"]
        rjob["Replacement Job, run by a CronJob every minute: scoped API token, removes the old voter, mints a join token"]
        c90["Service 8090: REST API and Ruralz Console"]
        c91["Service 8091: L4 passthrough for the Control Stream"]
        c92["Headless Service 8092: Raft peers"]
        cwh["Conversion webhook Service, port OQ-deployment-topologies-13, Planned (M3)"]
        nst["StatefulSet ruralzd: Parallel, volume for RURALZ_DATA_DIR, zone spread"]
        sat["Projected volume: audience-bound, short-lived service account token and fingerprint ConfigMap"]
        hpa["HorizontalPodAutoscaler: CPU plus Pods metrics"]
        pdb["PodDisruptionBudgets"]
        nlb["Service type LoadBalancer: 8080, 8443"]
    end
    subgraph app["Namespace bound to an Environment"]
        cr["Route, Upstream and Policy objects"]
    end
    ss["State Store"]
    helm --> c0
    helm --> nst
    helm --> hpa
    crds --> k8s
    cr --> k8s
    bsec -.->|"process configuration at first serve"| c0
    bsec -.->|"credential"| job
    job -.->|"POST /api/v1/replicas"| c90
    job -.->|"join token"| cn
    job -.->|"server CA and trust root fingerprints"| sat
    rjob -.->|"DELETE, then POST /api/v1/replicas"| c90
    rjob -.->|"join token after volume loss"| cn
    cn -.->|"Join, then Raft"| c92
    c92 --> c0
    c90 --> c0
    c91 --> c0
    k8s -.->|"conversion requests"| cwh
    cwh --> c0
    c0 -.->|"CRD watch, bound namespaces only; issuer discovery and keys"| k8s
    c0 -.->|"read Git objects"| git
    sat --> nst
    nst -.->|"Node dials 8091, Enroll with the projected token"| c91
    hpa -.->|"scale"| nst
    pdb -.-> nst
    clients --> nlb
    nlb --> nst
    nst --> ss
```

### T5 and T6: VMs with systemd and edge sites

**T5.** One `ruralzd` service per VM keeps `${RURALZ_DATA_DIR}` on local disk; two per network namespace: Not planned ([listeners](../architecture/11-scalability-and-distributed-state.md#so_reuseport-and-listeners)). Linux `ruralzd` archives ship these files of `deploy/systemd/`:

| File | Contents |
|---|---|
| `ruralzd.service` | `Type=notify`, `NotifyAccess=all`, user and group `ruralz`; data directory `/var/lib/ruralz` (`StateDirectory=`, mode 0700); settings from `/etc/ruralzd/ruralzd.env`; the admin token is the file `/etc/ruralzd/admin-token`, mode 0640 with group `ruralz`, outside `RURALZ_SECRET_ROOT`, never a systemd credential, which systemd hides from `ExecReload` processes and so from a handover successor; `ExecReload` runs the helper on `/usr/local/bin/ruralzd`; `TimeoutStartSec=90`, which reloads share, above the helper's wait; `TimeoutStopSec=40`; `KillMode=control-group`; `Restart=on-failure`, so a crash or SIGKILL boots Last-Known-Good; `WatchdogSec=30s` (target), which `ruralzd` answers with `WATCHDOG=1` ([Handover under systemd](02-zero-downtime-upgrades-and-hot-reload.md#handover-under-systemd)); `LimitNOFILE=65536`, above the connection ceilings ([Bounded resources](../architecture/03-data-plane.md#bounded-resources)); hardening: no new privileges, only `CAP_NET_BIND_SERVICE`, `ProtectSystem=strict` with writes only to the data directory, and the kernel, device and namespace protections; systemd 247 or newer |
| `ruralzd-handover` | `ruralzd-handover BINARY [TIMEOUT_SECONDS]`: starts `BINARY` in the unit's cgroup with the unit's environment; exits 0 once `holder.json` names it (it reads only `pid`), 1 if it exits first, and after 75 s (target) stops it with SIGTERM, then SIGKILL 10 s later, and exits 1; a usage error exits 2. It checks every 0.2 s and counts those sleeps, so a clock step never shortens the wait |
| `ruralzd.sysusers` | The sysusers.d entry for `/etc/sysusers.d/ruralzd.conf`: `systemd-sysusers` creates the system user and group `ruralz`, with an automatic system ID, home `/var/lib/ruralz` and no login shell |
| `ruralzd.env`, `99-ruralzd.conf` | Example `EnvironmentFile` for `/etc/ruralzd/ruralzd.env`, mode 0600: `RURALZ_CONFIG`, and commented out every other [process setting](../_meta/foundation-pack.md#2-canonical-names) a Node on a VM may need; sysctl `net.ipv4.tcp_migrate_req = 1` for `/etc/sysctl.d/` |

The binary and the helper install as `/usr/local/bin/ruralzd` and `/usr/local/bin/ruralzd-handover`, `systemd-sysusers` creates the user from the sysusers.d entry, and the admin token file then takes the group `ruralz`. `systemctl reload ruralzd` after replacing the binary runs the [handover](02-zero-downtime-upgrades-and-hot-reload.md#handover-under-systemd); `systemctl stop` Drains both processes during one, so `TimeoutStopSec` MUST exceed the 30 s exit bound (target) ([Drain timeline](02-zero-downtime-upgrades-and-hot-reload.md#drain-timeline-defaults)).

In Control mode `ruralzd.env` names Ruralz Control and the Enrollment token instead of a Bundle directory, `RURALZ_CONFIG=ruralz-control://HOST:8091` and `RURALZ_ENROLLMENT_TOKEN_FILE`, whose file takes mode 0640 with group `ruralz` outside `RURALZ_SECRET_ROOT` ([Node process configuration](../architecture/04-control-plane-and-gitops.md#node-process-configuration)); the unit, the handover and the stop are the same.

Ruralz Control replicas run on VMs too, one per host, alone or beside a Node. Linux `ruralz-control` archives ship the replica's files of `deploy/systemd/`:

| File | Contents |
|---|---|
| `ruralz-control.service` | `Type=notify`; user and group `ruralz-control` and data directory `/var/lib/ruralz-control` (`StateDirectory=`, mode 0700), both apart from a Node's, so a `ruralzd` on the same host never reads the Control Store or its keys; settings from `/etc/ruralz-control/ruralz-control.env`, the [process configuration](../architecture/04-control-plane-and-gitops.md#process-configuration) `/etc/ruralz-control/ruralz-control.yaml` and the admin token `/etc/ruralz-control/admin-token`, mode 0640 with group `ruralz-control`; `ExecReload` sends the SIGHUP that reads the process configuration again; `TimeoutStartSec=90`; `TimeoutStopSec=30`, above the 10 s a leader may take to hand over and the 5 s its ports take to close (target); `KillMode=control-group`; `Restart=on-failure`, so a crash or SIGKILL restarts the replica on its Control Store; `WatchdogSec=30s` (target), which `ruralz-control` answers with `WATCHDOG=1` ([Readiness on port 9902](../architecture/04-control-plane-and-gitops.md#readiness-on-port-9902)); `LimitNOFILE=65536`, for a connection per Node beside the REST API, the peers and the Control Store's files; the hardening of `ruralzd.service` with no capability at all, since every port is above 1023; systemd 247 or newer |
| `ruralz-control.sysusers` | The sysusers.d entry for `/etc/sysusers.d/ruralz-control.conf`: the system user and group `ruralz-control`, with an automatic system ID, home `/var/lib/ruralz-control` and no login shell |
| `ruralz-control.env` | Example `EnvironmentFile` for `/etc/ruralz-control/ruralz-control.env`: `RURALZ_ADVERTISE`, which the first replica needs when it first starts, and the optional settings |

The binary installs as `/usr/local/bin/ruralz-control`, and the process configuration and every file it names take the group `ruralz-control`. The first replica creates its Control Store when it first starts. A replica that joins one, and a restore, fill the data directory before that, as the service's user, since the files `ruralz control join` and `ruralz control restore` write there are for their owner alone:

```bash
install -d -o ruralz-control -g ruralz-control -m 0700 /var/lib/ruralz-control
runuser -u ruralz-control -- ruralz control join --data-dir /var/lib/ruralz-control \
  --advertise control-2.example.internal:8092 --join-token-file /etc/ruralz-control/join-token
systemctl enable --now ruralz-control
```

`systemctl reload ruralz-control` applies a changed process configuration, as the file's change does by itself. `systemctl stop` and `systemctl restart` send SIGTERM, on which a leader hands its leadership over before its ports close; an upgrade replaces the binary and restarts one replica at a time ([Control plane upgrades](02-zero-downtime-upgrades-and-hot-reload.md#control-plane-upgrades)).

**T6.** A multi-Node site needs a local `redis` State Store; one Node MAY use `memory`. Nodes pull signed Revisions from a site mirror by default, verifying offline, or in Control mode dial 8091 when the uplink allows; certificates live 30 days (target), so a Node offline longer re-enrolls in the background on its return, with a fresh token, and a restarted detached Node keeps the revocations persisted in its data directory (pack 8.11).

Clusters of one Environment promote one at a time (OQ-control-plane-and-gitops-4), so one site stops the rest: an uplink lost mid-Rollout fails a multi-Node site's batch, stopping promotion until an `operator` retries; a canary gate under 200 requests (target) pauses. Intermittent or low-traffic sites, and Environments above 50 sites (hypothesis), SHOULD use file mode or several Environments (OQ-deployment-topologies-4):

```text
Per canary Cluster   canary.bake + 3 batches × max(30 s, 3 × 15 s heartbeats) = bake + 135 s, plus ACKs (target)
500 sites            500 × (15 min + 135 s) = 500 × 17.25 min ≈ 6 days                          (hypothesis)
```

### T7 and T8: per-team and multi-cluster

**T7.** A Bundle has one Gateway, so a team needing its own blast radius or pace needs its own Bundle and Clusters, under its own or a shared Ruralz Control. A shared one serves several Bundles through its [process configuration](../architecture/04-control-plane-and-gitops.md#process-configuration): `git.url`, `git.branch` and `git.credentialsFile` keep the repository holding `control/` and, in `bundle/`, the default Bundle; each `git.bundles[]` entry binds its `environments[]` to the Bundle in `directory` of the repository at `url` and `branch`, with a `credentialsFile`, `knownHostsFile` and `caFile` of its own; and `webhooks[].source` names any of these repositories. RBAC binds each team's roles per Environment. Teams may instead share one Bundle with per-directory code owners and RBAC per Environment and Cluster.

**T8.** With `promotion.from: staging`, a commit reaches `prod` only after its `staging` Revision reached `complete` (pack 8.1). A Cell splits at whichever [Cell sizing](../architecture/11-scalability-and-distributed-state.md#cell-sizing) ceiling in [Sizing defaults](#sizing-defaults) saturates first.

### T9: multi-region with Cells

Each Region's Nodes resolve their own `stateStore.url` through `secretRef`, so Regions share one Revision and no request crosses Regions to a State Store (pack 8.13). Raft voters SHOULD share the home Region; remote Nodes dial it until read-only relays without signing keys serve them, Planned (M4), their 8092 feed pending OQ-control-plane-and-gitops-15 ([Relay feed](../architecture/04-control-plane-and-gitops.md#relay-feed)); losing a Region's relays is OQ-deployment-topologies-17.

Losing the home Region stops Enrollment and Rollouts everywhere, so active-active Regions SHOULD each hold R / (R − 1) times their peak share (target) ([Home Region loss](../architecture/11-scalability-and-distributed-state.md#topologies)) in every Cell resource, within Cell ceilings: Nodes, State Store calls under 50% of shard capacity (hypothesis), client limits above 10 × N_serving (target). A shared Revision allows up to R × each limit (target) unless Consumers are Region-pinned or quotas divided.

*Figure 5: T9 Cells; no edge crosses a Region to a State Store.*

```mermaid
flowchart TB
    git["Git repository"]
    geo["Geo DNS or anycast"]
    subgraph ra["Region eu-west-1: home Region"]
        ctl["Ruralz Control: three Raft voters"]
        subgraph ca1["Cell: Cluster prod-eu-west-a"]
            na1["Nodes"]
            sa1["State Store"]
        end
        subgraph ca2["Cell: Cluster prod-eu-west-b"]
            na2["Nodes"]
            sa2["State Store"]
        end
    end
    subgraph rb["Region us-east-1"]
        rly1["Relay 1, zone a, Planned (M4)"]
        rly2["Relay 2, zone b, Planned (M4)"]
        subgraph cb1["Cell: Cluster prod-us-east"]
            nb1["Nodes"]
            sb1["State Store"]
        end
    end
    git -.->|"fetch"| ctl
    geo --> na1
    geo --> na2
    geo --> nb1
    na1 --> sa1
    na2 --> sa2
    nb1 --> sb1
    na1 -.->|"Control Stream 8091"| ctl
    na2 -.->|"Control Stream 8091"| ctl
    nb1 -.->|"Control Stream 8091 to a relay"| rly1
    nb1 -.-> rly2
    nb1 -.->|"direct to the home Region before relays"| ctl
    rly1 -.->|"relay feed on 8092, pending OQ-control-plane-and-gitops-15"| ctl
    rly2 -.-> ctl
```

### T10: hybrid managed Ruralz Control with self-hosted Nodes

A managed party (Ruralz Cloud, no milestone yet, OQ-vision-and-positioning-3, or a platform team) operates `ruralz-control` and its Control Store, the customer Nodes and the State Store: Control mode across a network boundary, Planned (M2), per [Managed cloud](../vision/01-vision-and-positioning.md#managed-cloud):

- **Same binaries (P1).** Both sides run the public `ruralzd` and `ruralz-control` images: no fork, license key, feature gating or cloud-only hook.
- **One tenant per deployment** (pack section 1).
- **Crossings.** Nodes dial 8091 over mTLS, opening no inbound port. The managed side dials the customer's forge (write credentials only for write-back) and Plugin registry (online Plugin check, and the pull-through relay Nodes pull Plugins through); the forge sends webhooks to 8090 (private forges and registries: OQ-deployment-topologies-10). Secrets and State Store data stay with the customer.
- **Customer-held trust root.** The customer SHOULD keep the offline anchor-set key (OQ-deployment-topologies-9).
- **Exit.** `ruralz control backup` and `restore` move to a self-hosted T3; Nodes re-enroll while serving.

*Figure 6: T10 hybrid.*

```mermaid
flowchart LR
    subgraph managed["Managed side: Ruralz Cloud or a platform team"]
        ctl["Ruralz Control: dedicated replicas for one customer"]
        cst["Control Store"]
        con["Ruralz Console and REST API on 8090"]
    end
    subgraph cust["Customer network"]
        subgraph cell["Cell: Cluster prod"]
            lb["L4 load balancer: 8080, 8443"]
            n1["Node: ruralzd"]
            n2["Node: ruralzd"]
            ss["State Store"]
        end
        up["Upstreams and AIProviders"]
        sp["Secret providers"]
        otel["OpenTelemetry collector"]
        root["Offline trust-root key"]
        git["Customer Git forge"]
        oci["Customer OCI registry: Plugins"]
        ops["Customer operators and CI"]
    end
    lb --> n1
    lb --> n2
    n1 --> ss
    n2 --> ss
    n1 --> up
    n2 --> up
    n1 -.-> sp
    n1 -.-> otel
    n1 -.->|"Control Stream, dial 8091, mTLS"| ctl
    n2 -.->|"Control Stream, dial 8091, mTLS"| ctl
    n1 -.->|"Plugins by digest through the relay"| ctl
    ctl --> cst
    con --> ctl
    ctl -.->|"Git reads, write-back pushes"| git
    git -.->|"webhooks to 8090, HMAC"| con
    ctl -.->|"online Plugin check, relay pulls by digest"| oci
    ops -.->|"8090, RBAC and audit"| con
    root -.->|"anchor sets signed offline"| ctl
```

## Network and ports

Ports follow pack 8.4; Ruralz Control never dials a Node, and Nodes never dial each other.

| Port | Process | Who connects | Exposure | Authentication | Planned |
|---|---|---|---|---|---|
| 8080 TCP | `ruralzd` | Clients via the balancer | Client networks | Consumer credentials per Policy | |
| 8443 TCP | `ruralzd` | Clients via the balancer | Client networks | TLS; Consumer credentials | |
| 8443 UDP | `ruralzd` | HTTP/3 clients when `http3: true` | Client networks, UDP balancer; off in FIPS builds, Planned (M5) | QUIC; Consumer credentials | Planned (M3) |
| 9901 TCP | `ruralzd` | Probes, scrapers, operators | Operator networks; binds all interfaces, so network policies SHOULD fence it | Only `/healthz` and `/readyz` unauthenticated ([Admin ports](../architecture/08-security-and-identity.md#admin-ports)) | |
| 8090 TCP | `ruralz-control` | Operators, CI, forge webhooks | Operator networks; the forge | Sessions or tokens, RBAC, audit log; HMAC for webhooks | Planned (M2) |
| 8091 TCP | `ruralz-control` | Every Node | Node networks, L4 passthrough | mTLS, per-Node certificates; for `Enroll`, a one-time token or, in T4, a projected service account token | Planned (M2) |
| 8092 TCP | `ruralz-control` | Other replicas; relays and token `Join` pending OQ-control-plane-and-gitops-15 | Replica networks only; unused with `postgres` | mTLS peer certificates; Node certificates rejected | Planned (M2); relays Planned (M4) |
| 9902 TCP | `ruralz-control` | Probes, scrapers, operators | As 9901 | As 9901 | Planned (M2) |

| Flow | From | To | Topologies |
|---|---|---|---|
| State Store calls, TLS, authenticated | Nodes | Own Cell's State Store only | With `redis` |
| Pulls by digest | Nodes, CI, Ruralz Control | OCI registry or mirror | Revisions: T2, T6; Plugins: Nodes in file mode, Ruralz Control for the Nodes it relays to in Control mode |
| Git reads, write-back pushes | Ruralz Control leader, CI | Git forge | T3, T4, T7 to T10 |
| CRD watch and status; service account issuer discovery and keys; conversion webhook, Planned (M3) | Ruralz Control leader; API server | Kubernetes API or the cluster's OIDC issuer; `ruralz-control` | T4 |
| Secret, discovery reads | Nodes | Kubernetes API or Vault | Those providers |
| Upstream calls, JWKS, telemetry | Nodes; Ruralz Control telemetry | Upstreams, IdPs, OpenTelemetry collector | All |

Balancers follow [L4 load balancing](../architecture/11-scalability-and-distributed-state.md#l4-load-balancing): `/readyz` checks on 9901, TLS passthrough, no stickiness, idle timeout above the Node's 120 s (target), 30 to 60 s slow start (target). Across Regions only 8091, 8092, telemetry, backups, configured Upstreams and calls to a single-Region forge, registry or 8090 cross.

## Bootstrap and enrollment

### File-mode bootstrap

A file-mode Node needs no Enrollment: at first boot it creates `node.id` under `${RURALZ_DATA_DIR}/identity/`, loads `RURALZ_CONFIG`, resolves every `secretRef` and boots a valid Bundle, else Last-Known-Good, else stays not ready (pack 8.2); signed pulls need a process-configuration trust policy ([Security and identity](../architecture/08-security-and-identity.md)).

### Control-mode bootstrap

This order brings up T3, T4, T5 and T10; later Nodes repeat steps 6 to 8.

1. **State Store.** Primary and replica with failover across zones, `noeviction` where limit keys live ([State Store availability](../architecture/11-scalability-and-distributed-state.md#state-store-availability)).
2. **First replica.** `ruralz control serve` on an empty Control Store creates or loads the CAs and leads, with the trust root's public key, Git source and Plugin trust policy from [process configuration](../architecture/04-control-plane-and-gitops.md#process-configuration); after install, no replica of any ordinal does.
3. **First administrators and anchor set.** Steps 4 and 6 need an `admin` and a `security-admin`; creating the first uses the [bootstrap credential](../architecture/04-control-plane-and-gitops.md#bootstrap-credential): the chart's Secret in T4, else the `${RURALZ_DATA_DIR}/bootstrap-credential` file step 2 writes. Each account's person redeems its enrollment token at `POST /api/v1/access/enroll` with a password of their own and scans the TOTP enrollment the answer returns. The deployment signs nothing (`RZ-CP-014`) before its first anchor set: the trust root's holder signs `nextAnchorSet` of `GET /api/v1/trust` offline with [`ruralz trust sign`](../reference/01-cli-and-api-surface.md#trust-root-verbs), and the `security-admin` uploads it in Ruralz Console Settings or at `POST /api/v1/trust/anchor-sets`.
4. **More replicas.** An `admin` gets a one-time join token from `POST /api/v1/replicas` or Ruralz Console; on the new host, `ruralz control join --peer <leader>:8092 --advertise <self>:8092 --join-token-file <file>` stores a peer certificate, then `serve` starts a voter once caught up. `join` runs only while the data directory lacks a peer certificate; after volume loss, `DELETE /api/v1/replicas/{serverId}` removes the old voter, then mint a token. In T4 the bootstrap Job mints the install's join tokens, and after volume loss the replacement Job does both.
5. **Environments and Clusters.** Commit `control/environments.yaml` and `control/clusters.yaml`; one Revision per Environment is signed.
6. **Enrollment token.** A `security-admin` runs `ruralz node token --cluster prod-eu-west`: one-time, valid 1 hour (target), pinning the 8091 server CA and trust root. T4 pods need none: each enrolls with its projected service account token, pinned by the bootstrap Job's fingerprint ConfigMap ([Enrollment per topology](#enrollment-per-topology)).
7. **Node start.** Started with `RURALZ_CONFIG=ruralz-control://HOST:8091` and `RURALZ_ENROLLMENT_TOKEN_FILE` naming the step 6 token ([Node process configuration](../architecture/04-control-plane-and-gitops.md#node-process-configuration)), the Node generates a key pair and calls `Enroll` on 8091.
8. **First delivery.** It persists its identity, opens the Control Stream, activates its Cluster's Snapshot and ACKs; `/readyz` returns 200.

*Figure 7: Control-mode bootstrap order.*

```mermaid
sequenceDiagram
    autonumber
    participant Op as Operator or provisioning job
    participant R1 as First replica, ordinal 0
    participant R2 as Second replica, ordinal 1
    participant G as Git repository
    participant N as New Node
    Op->>R1: ruralz control serve on an empty Control Store
    R1->>R1: generate CAs, elect itself leader
    Op->>R1: first admin and security-admin with the bootstrap credential
    Op->>R1: first anchor set, signed offline by the trust root
    Op->>R1: POST /api/v1/replicas for a one-time join token
    Op->>R2: ruralz control join with peer, advertise and token file
    R2->>R1: Join over 8092, receive a peer certificate
    Op->>R2: ruralz control serve
    R2->>R1: connect over 8092, added as voter once caught up
    Op->>G: commit control/environments.yaml and control/clusters.yaml
    R1->>G: read Git objects, build and sign one Revision per Environment
    Op->>R1: ruralz node token for Cluster prod-eu-west
    R1-->>Op: one-time token with CA fingerprints
    Op->>N: token as a secret file
    N->>R1: Enroll on 8091 with a CSR, server CA pinned
    R1-->>N: certificate chain and root-signed anchor set
    N->>R1: Stream over mTLS, Hello without an active digest
    R1-->>N: Snapshot of the Cluster's assignment
    N-->>R1: Ack, then readyz returns 200
```

### Enrollment per topology

| Topology | Token minted by | Identity storage | Re-enrollment when |
|---|---|---|---|
| T3, T5 | `security-admin`, or a job with a Cluster-scoped API token under quota and Node cap | Local disk | Identity lost, certificate expired, Environment changed |
| T4 | None: each pod presents its projected service account token, audience-bound, short-lived and refreshed by the kubelet ([source](https://kubernetes.io/docs/tasks/configure-pod-container/configure-service-account/#serviceaccount-token-volume-projection)), which Ruralz Control verifies against the cluster's OIDC issuer, so no standing enrollment secret lives in the cluster (below) | Persistent volume per pod | Volume deleted; scale-in leftovers (OQ-deployment-topologies-3) |
| T6 | The installer while the uplink works | Local disk | Offline beyond the certificate lifetime |
| T9 | As T3 or T4, against the home Region | As T3 or T4 | Also after a restore without a revocation list |
| T10 | Customer `security-admin` or job, on the managed side | Customer disks | Also on exit |

Ruralz Control trusts T4 pods through process configuration `enrollment.serviceAccounts[]`, applied on reload: each entry has a `cluster`, the OIDC `issuer` URL, an `audience`, the `subjects[]` it admits as `NAMESPACE/NAME` and an optional `caFile`, the CA bundle for reaching the issuer. A pod enrolls into the entry's Cluster when that issuer signed its token for that audience and one of those subjects. The pod's `RURALZ_ENROLLMENT_TOKEN_FILE` names its projected token, and the same projected volume carries the ConfigMap the bootstrap Job writes with the fingerprints of the 8091 server CA and the trust root, which pin the pod's first dial as a minted token's fingerprints do. That ConfigMap, `<release>-enrollment-pins`, holds the keys `serverCaSha256` and `trustRootSha256`, projected as files beside the token, and the Node reads them from the token file's directory; the bootstrap Job writes it, and the replacement Job's CronJob rewrites it whenever Ruralz Control serves other fingerprints, as after a rebuild.

`Enroll` rate limits and lockouts are keyed by source address plus the token's Cluster: 10 failures in 10 minutes (target) lock out only that pair, so behind NAT (T10, many T4 clusters) one Cluster's Nodes share a limit and lockout while other Clusters behind the address keep theirs. Each Cluster's rate MUST cover its largest scale-out step per egress address, such as growing from 10 to 100 Nodes in 2 minutes, 90 Enrolls (target); mint tokens just in time and alert on RZ-CP-001 bursts. A serving Node refused with `RZ-CP-003`, after an expiry, restore or rebuild, re-enrolls in the background without leaving service ([HA and DR](04-high-availability-and-disaster-recovery.md#re-enrollment-after-a-restore-or-rebuild)).

## Configuration delivery per topology

| Topology | Source of truth | Path to Nodes | Canary and rollback | Verification |
|---|---|---|---|---|
| T1 | Local source Bundle | CLI render, atomic rename | None | Digest only |
| T2 directory | Git, rendered by CI | Atomic directory replacement | Only if CI stages it; replace again | Filesystem trust root |
| T2 OCI, T6 mirror | Git, built by CI | `ruralz bundle push --oci`; jittered poll, pull by digest | Only through a staged reference; push an older Revision again, signed at a new sequence | Sigstore, `enforce`, signed Environment and sequence |
| T3, T5, T7 to T10 | Git, the customer's in T10 | Rollout over the Control Stream, through relays in T9 | `Cluster.spec.rollout`; `ruralz rollout rollback`; Clusters in turn | Ruralz Control signature, end to end |
| T4 | Git or one bound namespace per Environment | As T3, CRDs assembled into a Bundle | As T3, namespace sources included | As T3 |
| T6 Control mode | Git | As T3 when connected | As T3; lagging or thin sites stop promotion (T6) | As T3; re-enrollment after 30 days offline (target) |

Rules:

- **Equal digests, equal behavior.** Only `secretRef` values and `RURALZ_*` settings differ between Nodes, so Region-specific values use `secretRef` (OQ-configuration-model-12 (a)).
- **No mixed modes in one Cluster.** Moving from T2 to T3 replaces Nodes: a Node restarted in Control mode stays not ready until it enrolls and activates a Revision (pack 8.11), so move Nodes one at a time, or add enrolled Nodes before draining file-mode ones.
- **Last-Known-Good follows the mode:** on activation in file mode, at the promoted digest in Control mode (pack 8.2).

## Sizing defaults

Starting points; [Capacity planning](03-capacity-planning.md) replaces them with its formulas.

| Item | Starting value | Owner |
|---|---|---|
| Node container | 4 vCPU (target); 4 GiB (hypothesis) fits only idle TLS connections and the default buffered-bytes and state-table ceilings; the fixed ceilings' worst case, about 19 GiB plus snapshots, needs 32 GiB (hypothesis, [Bounded resources](../architecture/03-data-plane.md#bounded-resources)). Size memory by `GOMEMLIMIT` below; an L4 connection cap does not bound it (OQ-capacity-planning-5). Plugins add `limits.maxPluginMemoryBytes`, 2 GiB by default (target) | [Capacity planning](03-capacity-planning.md); [Data plane](../architecture/03-data-plane.md#bounded-resources) |
| Planning throughput | 16,000 rps per 4-vCPU Node of HTTP/1.1 traffic with `auth.jwt` and `ratelimit`, at half saturation (target) | [Capacity planning](03-capacity-planning.md#coefficients) |
| `GOMEMLIMIT` | At least max(M_node, M_flood), 90% of the container limit (target) | [Capacity planning](03-capacity-planning.md#formulas) |
| Nodes per Cluster | At least three in two or more equal zones (target), scaling out at 40% CPU with two zones, 53% with three, 60% with four (target); unequal zones at 80% × (N − N_largest_zone) / N (target) | [Autoscaling signals](../architecture/11-scalability-and-distributed-state.md#autoscaling-signals) |
| Nodes per Cell | 1,000 at most (target) | [Cell sizing](../architecture/11-scalability-and-distributed-state.md#cell-sizing) |
| State Store calls per Cell | 800,000 per second (hypothesis), binding at about 160 Nodes of 5,000 calls per second (hypothesis) | [Bottlenecks](../architecture/11-scalability-and-distributed-state.md#cell-and-cluster-bottlenecks) |
| State Store shards per Cell | 16 at most (target); GCRA at 50% of about 100,000 calls per second each (hypothesis); memory at 70% of `maxmemory` (target) | Cell sizing |
| State Store client limit | Above 10 × N_serving, a MUST above 900 Nodes (target) | Same |
| Ruralz Control voters | Three, or five to survive two failures (target) | [Sizing and failover](../architecture/04-control-plane-and-gitops.md#sizing-and-failover) |
| Ruralz Control replicas; relays per Region | ceil(N / 5,000) + 1 across zones, at least the voters, N counting relay-served Nodes; relays with N_region (hypothesis) | [Scaling Ruralz Control](../architecture/11-scalability-and-distributed-state.md#scaling-ruralz-control-and-the-state-store) |
| Nodes per Ruralz Control deployment | 10,000, counting every Environment and relay-served Node (target) | [Heartbeat](../architecture/04-control-plane-and-gitops.md#heartbeat-and-backpressure) |
| `${RURALZ_DATA_DIR}` volume | 1 GiB (hypothesis) | [Capacity planning](03-capacity-planning.md) |
| Ruralz Control replica | 2 vCPU and 4 GiB (hypothesis) for Snapshots in flight, send queues, Raft log and Revisions | Same |

A first-order example, one Cell at the three-zone threshold. The planning throughput counts no State Store round trip, so each blocking `redis` call adds Capacity planning's per-call CPU, and 5,000 calls per second per Node (hypothesis) suits only unknown mixes:

```text
Peak                 60,000 rps of JWT and rate-limited traffic, one ratelimit per request (hypothesis)
Per-Node capacity    32,000 rps × 0.53 ≈ 16,960 rps per 4-vCPU Node, upper bound       (hypothesis)
With 30% headroom    60,000 × 1.3 = 78,000 rps → 78,000 / 16,960 ≈ 4.6                (hypothesis)
Nodes                5, rounded up to 6 for two per zone                             (hypothesis)
State Store calls    admitted rps × blocking calls per request = 60,000 × 1 GCRA
                     = 60,000 calls/s at peak, 78,000 with headroom                   (hypothesis)
Shards               ceil(78,000 / 50,000 at 50% of a shard) = 2, each with a replica  (hypothesis)
Ruralz Control       3 voters; ceil(6 / 5,000) + 1 = 2 replicas → 3                   (hypothesis)
Node memory          20,000 × 96 KiB + 256 MiB = 2.2 GiB                              (target)
                     + 512 MiB maxBufferedBytes + about 475 MiB state tables ≈ 3.2 GiB (hypothesis)
                     idle connections only
GOMEMLIMIT           ≥ max(M_node, M_flood), M_flood holding 6,250 MiB of in-flight
                     units on every Node, so the container exceeds 4 GiB               (hypothesis)
maxReplicas bound    ≤ shards × 50,000 / (per-Node rps × blocking calls per request)
                     RA-2: ceil(30 × 16,960 × 1 / 50,000) = 11 shards, within 16        (hypothesis)
```

`maxReplicas` MUST NOT exceed that bound (hypothesis); autoscaling misses State Store saturation, so alert on script CPU, the Cell sizing signal.

## Reference architectures

### RA-1: single team on VMs in file mode

One team's internal APIs in one Region, Planned (M2) for OCI pull.

| Component | Count and placement | Notes |
|---|---|---|
| Nodes | Four VMs, two per zone, systemd (T5); peak CPU at most 40% each (target) | Last-Known-Good on local disk |
| Configuration | CI: `ruralz bundle validate`, `ruralz bundle build` and `ruralz bundle push --oci <registry>/<repository>:<tag>`, Sigstore-signed, each with `--env prod --environments control/environments.yaml`, which push needs to render without Ruralz Control | Nodes poll with jitter, pull by digest, verify offline |
| State Store | `redis` primary and replica across zones | Rate Limits exact per Cell |
| Load balancer | L4 on 8080 and 8443, `/readyz` checks on 9901 | TLS passthrough |

Failure behavior: a lost zone leaves two Nodes under 80% CPU (target); a registry outage stops changes, not traffic.

### RA-2: single-Region production on Kubernetes

A platform team serving product teams in one Region, Planned (M2).

| Component | Count and placement | Notes |
|---|---|---|
| Ruralz Control | Three pods in three zones | Hourly `ruralz control backup` (target) off-cluster, revocation list exported beside it (proposed) |
| Nodes | HorizontalPodAutoscaler, 6 to 30 pods, at least two per zone (target) | Ceilings c per limit (T4) from `requests` / 30, admitting 20% at 6 healthy pods and c per pinned client, to `requests` / 3, failing open up to 10 × `requests` (target) |
| Environments and Clusters | `staging` and `prod`, one Cluster each; `prod` `Environment.spec.promotion`: `from: staging`, `requireApproval`; its `Cluster.spec.rollout`: `strategy: canary`, `canary: {percent: 10, bake: 15m}` | Git sources; CRDs off |
| State Store | One per Cluster: 11 shards for 30 pods, each with a replica across zones (hypothesis, Sizing defaults) | Each Cluster is a Cell; script CPU alerts |
| Network | LoadBalancer Node Service; 8091 passthrough; 8090 behind an Ingress | Network policies keep 9901, 9902 and 8092 internal |

Failure behavior: a lost zone leaves at least four Nodes under 80% CPU at unchanged load (target), its stranded pods blocking scale-out until the [stranded pod runbook](04-high-availability-and-disaster-recovery.md#stranded-pods-on-kubernetes) force-deletes them (T4); a Ruralz Control outage freezes Rollouts and the Node count, not traffic; a bad Revision stops at the canary Nodes of `prod`.

### RA-3: multi-region active-active with Cells

A public API in two Regions with residency constraints, Planned (M4).

| Component | Count and placement | Notes |
|---|---|---|
| Home Region | Ruralz Control, three voters; Cells | Hourly backups (target) with the revocation list, copied to the second Region |
| Second Region | Cells; relays per Sizing defaults, at least two (hypothesis) | Relay feed pending OQ-control-plane-and-gitops-15 |
| Cells | One Cluster and State Store each | No cross-Region State Store dial |
| Steering | Geo DNS or anycast; Region-pinned tenants for spend-bearing Quotas | Up to R × each limit (target) |
| Capacity | R / (R − 1) of each Region's peak share, 100% of global peak with two (target), per Cell resource (T9) | Autoscaler minimums hold it |
| Environments | `prod` shared, or `prod-eu` and `prod-us` for divided quotas | Shares render from `${VAR}` |

Failure behavior: a lost Region's traffic moves to pre-provisioned capacity. A lost home Region also holds Rollouts and Enrollment until `ruralz control restore` runs in the other Region ([HA and DR](04-high-availability-and-disaster-recovery.md)), which MUST supply the exported revocation list, else every Node re-enrolls in the background while serving, at about 20 per second per leader (hypothesis), with tokens minted in batches under the minting quota.

## Open questions

| ID | Question | Options | Owner | Blocking? |
|---|---|---|---|---|
| OQ-deployment-topologies-3 | What happens to scaled-in Nodes' identities and volumes? | (a) Kept until certificates expire (current); (b) revoked after disconnection; (c) deleted and revoked | control-plane-and-gitops | No |
| OQ-deployment-topologies-4 | What changes serial promotion at the edge (T6)? | (a) Parallel waves (OQ-control-plane-and-gitops-4 (c)); (b) skipping failed Clusters, or lag-tolerant plans; (c) fewer, larger Clusters; (d) file mode (current) | control-plane-and-gitops | No |
| OQ-deployment-topologies-9 | In T10, who holds the offline trust-root key and Plugin trust policy? | (a) The customer (proposed), the root staying offline as in every deployment ([Revision signing](../architecture/04-control-plane-and-gitops.md#revision-signing-and-verification)); (b) the managed party | security-and-identity | No |
| OQ-deployment-topologies-10 | How does a managed Ruralz Control reach a forge or registry refusing inbound connections? | (a) Customer CI pushes Bundles and runs the Plugin check; (b) reachable mirrors; (c) both | deployment-topologies | No |
| OQ-deployment-topologies-13 | Which port serves the CRD conversion webhook, absent from pack 8.4? | (a) A new port in pack 8.4 (proposed); (b) a path on 8090 | deployment-topologies | Yes, before `ruralz.io/v1beta1`, Planned (M3) |
| OQ-deployment-topologies-14 | How does the chart scale in only below half of every threshold? | (a) Scale-down policies only (current); (b) an external autoscaler | deployment-topologies | No |
| OQ-deployment-topologies-17 | What do Nodes do when all their Region's relays are lost? | (a) Stay detached; (b) dial the home Region, sized to cover them | control-plane-and-gitops | Yes, for Planned (M4) |
| OQ-deployment-topologies-21 | Can small Nodes get a lower connection ceiling? | (a) Fixed (current, OQ-data-plane-1 (a)); (b) or (c) of OQ-data-plane-1, with OQ-capacity-planning-5 | data-plane | No |
| OQ-deployment-topologies-22 | Should a declared per-Node cap bound the derived ceiling, min(derived, cap), not replace it? | (a) Yes (proposed); (b) replace (current) | traffic-management-and-resilience | No |
