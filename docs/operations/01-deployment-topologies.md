# Deployment Topologies

## Summary

This document fixes where Ruralz runs: ten topologies with ports, bootstrap, starting sizes and three reference architectures, and ADR-0016's Kubernetes stance: a Helm chart and mirrored CRDs, Gateway API conformance deferred.

## Scope and non-goals

In scope: the sections below and [ADR-0016](../adr/0016-kubernetes-helm-and-crds.md). "Pack 8.4" names a section of the [foundation pack](../_meta/foundation-pack.md).

Non-goals: kinds and fields ([Configuration model](../architecture/02-configuration-model.md)); control-plane internals ([Control plane and GitOps](../architecture/04-control-plane-and-gitops.md)); per-Node limits ([Data plane](../architecture/03-data-plane.md#bounded-resources), [Scalability](../architecture/11-scalability-and-distributed-state.md#per-node-limits)); sizing formulas ([Capacity planning](03-capacity-planning.md)); upgrades ([Zero-downtime upgrades](02-zero-downtime-upgrades-and-hot-reload.md)); runbooks ([HA and DR](04-high-availability-and-disaster-recovery.md)); and Ruralz Cloud beyond T10.

## Topology catalog

A Node runs in one mode, chosen at boot, never merging sources ([System overview](../architecture/01-system-overview.md#deployment-modes)). File mode watches a source Bundle directory or a rendered one-file Bundle ([Rendered Bundle](../architecture/02-configuration-model.md#rendered-bundle)), or pulls a signed OCI Revision by digest, without Ruralz Control (P2); Control mode enrolls and receives Rollouts over the Control Stream it dials on 8091 ([ADR-0007](../adr/0007-control-stream-protocol.md)).

Ruralz Gateway is stateless (P4): a Node persists only identity, Last-Known-Good and caches under `${RURALZ_DATA_DIR}` (pack 8.11), which a reschedulable Node MUST keep on persistent storage (OQ-scalability-and-distributed-state-7).

| Topology | When to use | Components | Failure domain | Configuration delivery | Scaling | Planned |
|---|---|---|---|---|---|---|
| T1 Development single binary | Authoring, Plugin work, CI | `ruralz dev run`, or `ruralz test run --bundle` in CI, bound to loopback; `memory` State Store, which `--memory-state-store` forces on a Bundle that names another | The workstation | CLI render, Hot Reload | One Node | |
| T2 File mode | One team; no canary or audit | Nodes, L4 load balancer, `redis` State Store, CI, OCI registry | All Nodes reading one source | Rendered directory, or signed Revision by digest | Nodes to Cell ceilings, then Cells; declared per-Node ceilings bound fail-open | |
| T3 Cluster with Ruralz Control | Several authors, audit, canaries | Nodes, three `ruralz-control` replicas, State Store, Git | One Cluster per Rollout, stopped at canary | Rollout with ACK/NACK | Nodes by token; replicas by streams | |
| T4 Kubernetes (Helm, HPA, CRDs) | Kubernetes operators | Helm chart, CRDs, StatefulSets | As T2 or T3, across zones | As T2 or T3; CRDs via Ruralz Control | HorizontalPodAutoscaler | |
| T5 VM with systemd | No Kubernetes | systemd services, L4 load balancer | One VM per Node | As T2 or T3 | Add VMs; in-place Zero-Downtime Upgrade ([ADR-0015](../adr/0015-zero-downtime-upgrades-so-reuseport.md)) | |
| T6 Edge | Many small sites, intermittent links | Few Nodes and a State Store per site | One site | Mirror pull (default), or mostly detached Control mode | One Cluster per site | |
| T7 Per-team | Own blast radius or pace per team | A Bundle and Clusters per team | One team's Clusters | As T2 or T3 | Clusters per team; voters too with a Ruralz Control each | |
| T8 Multi-cluster | Staging and production, or several Cells | One Ruralz Control; Clusters in Environments | One Cluster, one Cell | Commit promotion | Clusters, then Cells, to 10,000 Nodes per Ruralz Control (target) | |
| T9 Multi-region with Cells | Latency, residency, Region failure | Cells per Region, home-Region voters, relays | One Cell; home Region loss stops changes | One Revision per Environment everywhere | Cells per Region; R / (R − 1) pre-provisioning | Planned (M4: Multi-region) |
| T10 Hybrid: managed Ruralz Control with self-hosted Nodes | Ruralz Control operated for you | Managed `ruralz-control` per customer; self-hosted Nodes and State Store | Management: one customer; traffic: each Cell | Outbound Control Stream | As T3 | Ruralz Cloud has no milestone |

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
    t9["T9 Multi-region with Cells, Planned (M4: Multi-region)"]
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

Three `ruralz-control` replicas, or five (Sizing defaults), form the Raft Control Store on 8092 ([ADR-0006](../adr/0006-control-store-raft-boltdb.md)); all serve 8090 and 8091, only the leader watching Git, signing, enrolling and running Rollouts ([Replica roles](../architecture/04-control-plane-and-gitops.md#replica-roles)). With the [Control Store in PostgreSQL](../architecture/04-control-plane-and-gitops.md#control-store-in-postgresql), Planned (M4: Multi-region), two or more replicas share a database in place of 8092. In an outage (P3) Nodes keep serving, restarted ones boot Last-Known-Good within 5 s (target), and new ones stay not ready: Clusters SHOULD keep 30% headroom above peak (target) ([Ruralz Control availability](../architecture/11-scalability-and-distributed-state.md#ruralz-control-availability)).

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

Per [ADR-0016](../adr/0016-kubernetes-helm-and-crds.md), the Helm chart `oci://ghcr.io/ravindu-rev/charts/ruralz` and the CRDs mirroring the ten kinds are applied in [Release artifacts](../engineering/04-release-versioning-and-compatibility.md#release-artifacts) order; Gateway API conformance is deferred beyond M5, an adapter needing no kind change (OQ-vision-and-positioning-4). A CRD version, such as `ruralz.io/v1beta1`, differs from the Bundle's, `ruralz/v1beta1`, only in group ([Kubernetes mapping](../architecture/02-configuration-model.md#kubernetes-mapping)).

The chart, `deploy/helm/`, installs Ruralz Control and Nodes, or Nodes alone, as StatefulSets with separate image tags. It needs Kubernetes 1.30 or newer, whose kubelet runs a `preStop` sleep by default, the label `topology.kubernetes.io/zone` on every schedulable Kubernetes node, and a release name of at most 32 characters from `[a-z0-9-]` that starts with a letter, since every object name is built on it. Older Kubernetes versions weaken two rules: below 1.35 a pod does not carry the zone label of its Kubernetes node, so `RURALZ_ZONE` is empty, and below 1.37 a rolling update ignores `maxUnavailable` and replaces one Node at a time ([source](https://kubernetes.io/docs/reference/command-line-tools-reference/feature-gates/)). `ruralzd` never reads CRDs; without Ruralz Control, Nodes use T2.

#### Chart values

`values.schema.json` holds the JSON Schema of every value, which Helm checks at install, upgrade, lint and template ([source](https://helm.sh/docs/topics/charts/#schema-files)), as two maps closed to unknown keys, `control` and `nodes`, beside Helm's own `global`. The templates refuse what a schema cannot state: no `nodes.config` without `control.enabled`, a `maxReplicas` below `minReplicas`, two `nodes.sysctls` entries of one name, a `control.config` with the `bootstrap.adminCredentialFile` the chart sets, an `enrollment.serviceAccounts[]` entry that admits this release's Nodes for another audience than their tokens carry, and a value that the release's `control.role` has no use for. A chart whose release does not serve several Regions, Planned (M4: Multi-region), also refuses what only such a deployment takes: relays, the `postgres` Control Store and a second address in `nodes.config`. No value holds a secret: the [Secrets](#chart-secrets-and-configmaps) below do.

| Value | Default | Rule |
|---|---|---|
| `control.enabled` | `true` | `false` installs Nodes alone; `nodes.config` is then required |
| `control.role` | `replica` | Planned (M4: Multi-region). `relay` makes a release of another Region than that of the replicas, whose `ruralz-control` pods are relays ([A release of relays](#a-release-of-relays)) |
| `control.replicas` | 3, or 2 relays | Three voters, or five; with the [Control Store in PostgreSQL](#control-store-in-postgresql) two or more ([Sizing defaults](#sizing-defaults)); any number of relays |
| `control.image.tag`, `nodes.image.tag` | The chart's `appVersion` | A tag of `ghcr.io/ravindu-rev/ruralz-control` and `ghcr.io/ravindu-rev/ruralzd`, with or without a digest: `TAG` or `TAG@sha256:<64 hex>` |
| `control.resources`, `nodes.resources` | 2 vCPU and 4 GiB; 4 vCPU and 4 GiB (hypothesis) | The container's `requests` and `limits`, which [Capacity planning](03-capacity-planning.md)'s formulas replace; the memory limit is required, and the chart sets `GOMEMLIMIT` to 90% of it (target), the share that `ruralz-control` and `ruralzd` take by themselves where the variable is unset |
| `control.persistence.size`, `nodes.persistence.size` | 20 GiB (target); 1 GiB (hypothesis) | The volume of each pod, fixed at install: Kubernetes refuses a change of a StatefulSet's volume claim templates |
| `control.partition` | 0 | Only ordinals from this number on take a new version |
| `control.cleanupJob` | `true`, for replicas alone | `false` leaves the clean-up Job out of the chart: the operator then takes the conversion webhook out of the CRDs after an uninstall ([Operating a release](#operating-a-release)) |
| `control.relay.advertise` | Empty: the Service `<release>-control-stream` | Planned (M4: Multi-region), for relays alone. `HOST:8091` as the release's Nodes dial it: for Nodes outside of this Kubernetes cluster, the name of a load balancer before that Service |
| `control.relay.home.api` | Empty | Planned (M4: Multi-region), for relays alone. `https://HOST:PORT` of 8090 in the home Region, where the replacement Job gets join tokens and the fingerprints; it then needs `control.config.relay.clusters`. Empty leaves both to the operator |
| `control.relay.home.stream` | Empty | Planned (M4: Multi-region), for relays alone. `HOST:8091` of the home Region, the [second address](../architecture/04-control-plane-and-gitops.md#a-second-address) of the Nodes; only with an empty `nodes.config` |
| `control.config` | For replicas `keyEncryptionKeyFile` and `trust.rootKeyFile`, under `/etc/ruralz/files` | The [process configuration](../architecture/04-control-plane-and-gitops.md#process-configuration) file, which holds the CRD bindings; the files it names are keys of `<release>-control-files` |
| `nodes.config` | Empty: this release's Ruralz Control | The Nodes' `RURALZ_CONFIG`, whose scheme selects the mode ([Node process configuration](../architecture/04-control-plane-and-gitops.md#node-process-configuration)). With `control.enabled`, a `ruralz-control://` address names this release's Ruralz Control, its Service or a balancer before it, since the Nodes pin its fingerprints, and so does a [second address](../architecture/04-control-plane-and-gitops.md#a-second-address), Planned (M4: Multi-region); Nodes of another deployment are a release of their own |
| `nodes.region` | Empty | The Nodes' `RURALZ_REGION`: the Region the release runs in, 1 to 63 characters from `[a-z0-9-]`. The name is the operator's own, one that `AIModel` `allowedRegions` list ([Data residency routing](../architecture/06-ai-llm-gateway.md#data-residency-routing)). A value wins over a `RURALZ_REGION` in `<release>-nodes-env`, which an empty one leaves in place |
| `nodes.http3` | `false` | `true` adds UDP 8443 to the Node Service and to the pods, for an `https` listener with `http3: true`. The Service then needs a load balancer that serves TCP and UDP at one address, which not every provider has ([source](https://kubernetes.io/docs/concepts/services-networking/service/#load-balancers-with-mixed-protocol-types)) |
| `nodes.mqtt`, `nodes.mqtts` | `false` | Planned (M4: Event ingress). Each adds a TCP port to the Node Service and to the pods, for the devices of an [MQTT listener](../architecture/07-multi-protocol.md#mqtt-listeners) that the Bundle has on it: `nodes.mqtt` adds 1883 for an `mqtt` listener, which is cleartext, and `nodes.mqtts` adds 8883 for an `mqtts` one. The load balancer has to keep a silent connection for longer than the listener's `mqtt.maxKeepAlive` ([L4 load balancing](../architecture/11-scalability-and-distributed-state.md#l4-load-balancing)) |
| `nodes.sysctls[]` | Empty | The `securityContext.sysctls` of the Nodes' pods, each a `name` and a `value`, both text: kernel settings that hold for the pod alone, such as the bounds of its [kernel memory](03-capacity-planning.md#kernel-memory). Kubernetes starts a pod only with settings that it calls safe or that the kubelet allows ([source](https://kubernetes.io/docs/tasks/administer-cluster/sysctl-cluster/)) |
| `nodes.autoscaling` | `minReplicas` 3, `maxReplicas` 6, CPU at 53% (target) | `minReplicas`, `maxReplicas`, `metrics` and `behavior` pass to the HorizontalPodAutoscaler |
| `nodes.rbac.discoveryNamespaces[]` | Empty | The Upstream namespaces whose EndpointSlices the Nodes watch |
| `nodes.rbac.secretNames[]` | Empty | The Secrets of the release's namespace that `provider: kubernetes` references read. The Nodes read no other, since those of Ruralz Control may share the namespace |

A Control-mode release names at least its Git source and the entry that admits its own Nodes, whose service account is `<release>-nodes`:

```yaml
control:
  config:
    git:
      url: https://git.example.com/shop/gateway.git
      branch: main
      credentialsFile: /etc/ruralz/files/git-token
    enrollment:
      serviceAccounts:
        - cluster: prod-eu-west
          issuer: https://oidc.example.com/clusters/eu-west
          audience: ruralz-control
          subjects: [ruralz/edge-nodes]   # release edge in namespace ruralz
```

#### Chart objects

`<release>` is the release's name. [A release of relays](#a-release-of-relays), Planned (M4: Multi-region), has some of these objects.

| Chart object | Rule |
|---|---|
| `ruralz-control` StatefulSet | `<release>-control`: a volume per pod, each pod advertising `<pod>.<release>-control-peers.<namespace>.svc:8092`. `podManagementPolicy: Parallel`, since a pod that waits for its join token is not ready and would otherwise keep Kubernetes from creating the replicas that can mint it ([source](https://kubernetes.io/docs/concepts/workloads/controllers/statefulset/#parallel-pod-management)). `RollingUpdate` with `control.partition` as its `partition`, so only pods at or above it update ([source](https://kubernetes.io/docs/concepts/workloads/controllers/statefulset/#partitions)). A change of a setting that applies at restart (`api`, `telemetry`, `controlStore.driver`, `controlStore.postgres`, the key-encryption keys, `signer`) replaces the pods; each replica applies any other by itself |
| `ruralz-control` Services | `<release>-control-api` for 8090, a load balancer or Ingress before it passing TLS through or verifying its certificate, which [names](../architecture/04-control-plane-and-gitops.md#certificates-and-replica-join) `<release>-control-api.<namespace>.svc`; `<release>-control-stream` for 8091, only L4 passthrough before it, for mTLS; headless `<release>-control-peers` for 8092, which publishes pods that are not ready, since replicas dial each other first; and, Planned (M4: Multi-region), `<release>-control-relays` for 8092 of the ready pods, which leads the relays of other Regions to any replica, only L4 passthrough before it. The [conversion webhook](../architecture/04-control-plane-and-gitops.md#conversion-webhook), `<release>-control-webhook` for 8093, answers the API server; the CRDs and the replicas' certificates name it |
| Bootstrap Job | `<release>-control-bootstrap-<hash>`, a plain Job named by a hash of its spec, which Kubernetes does not change in place. It is no Helm hook: `helm install --wait` waits for the replicas, which wait for the Job's tokens |
| Replacement Job | The CronJob `<release>-control-replacement`, every minute (target), with `concurrencyPolicy: Forbid`; each run ends within 5 minutes (target), and the next one is its retry |
| Clean-up Job | `<release>-control-cleanup`, a Helm hook of `post-delete` alone, which `helm uninstall` runs once the release is deleted, and waits for ([source](https://helm.sh/docs/topics/charts_hooks/)): it takes the release's conversion webhook out of the CRDs, which stay. The chart has it with a CRD binding and `control.cleanupJob`. It runs the image that the release ran, under a service account and a ClusterRole of its own, which are hooks too, since the release's are gone by then. It ends within 4 minutes (target), inside the 5 that Helm waits by default. Helm deletes the four objects once it succeeded; a Job that failed stays for a day (target), with its log |
| Node StatefulSet | `<release>-nodes`: `podManagementPolicy: Parallel`, so a not-ready pod blocks none, and no `replicas`, which the HorizontalPodAutoscaler owns; `RollingUpdate`, `maxUnavailable` matching the PodDisruptionBudget; a persistent `${RURALZ_DATA_DIR}` volume; in Control mode, a projected volume with what the pod enrolls with, whose fingerprint ConfigMap the pod waits for ([Enrollment per topology](#enrollment-per-topology)). `RURALZ_ZONE` is the pod's zone label, unless `<release>-nodes-env` holds a `RURALZ_ZONE`, which then stands, even an empty one: a label with characters outside `[a-z0-9-]` needs one, since `ruralzd` refuses to start on it. `RURALZ_REGION` is `nodes.region`, else the one in `<release>-nodes-env`, never the topology label: its names are the operator's own, those of `AIModel` `allowedRegions`, and without one a Node refuses each model that sets them |
| Zone loss | Pods on unreachable nodes count until force-deleted or their nodes removed (`node.kubernetes.io/out-of-service` taint), their zonal volumes stuck; HPA reads them as idle on scale-up (below). The [stranded pod runbook](04-high-availability-and-disaster-recovery.md#stranded-pods-on-kubernetes) force-deletes them and releases their volumes; a Node replacement on a new volume enrolls with its projected token, and a `ruralz-control` one joins through the replacement Job |
| Zone spread | `topologySpreadConstraints` on the zone label, `maxSkew: 1`, `whenUnsatisfiable: DoNotSchedule`, and on the Kubernetes node's name as a preference |
| Node Service | `<release>-nodes`: LoadBalancer for TCP 8080 and 8443, the ports the Bundle's listeners take, where it has any, with `externalTrafficPolicy: Local`, so `source.ip` is the client's address and only Kubernetes nodes with a ready Node get traffic ([source](https://kubernetes.io/docs/tasks/access-application-cluster/create-external-load-balancer/#preserving-the-client-source-ip)); UDP 8443 beside them with `nodes.http3`, and, Planned (M4: Event ingress), TCP 1883 with `nodes.mqtt` and TCP 8883 with `nodes.mqtts` |
| Probes | `/readyz` and `/healthz` on 9901, or 9902 for `ruralz-control`, over TLS once the pod's admin Secret holds a certificate; a pod that stopped accepting leaves its Services after two probes 2 s apart (target) |
| HorizontalPodAutoscaler | [Autoscaling signals](../architecture/11-scalability-and-distributed-state.md#autoscaling-signals) at their thresholds (target): CPU as a Resource metric, the rest as adapter Pods metrics, connections at 10,000 (target). Without a `behavior.scaleDown` of its own, a release removes at most one zone's share per stabilized period of 5 minutes (target); half-threshold scale-in is OQ-deployment-topologies-14. `minReplicas` holds the headroom and, without an adapter, peak connections / threshold; State Store shards bound `maxReplicas` ([Sizing defaults](#sizing-defaults)). As the Node count lags ([Warm-up](../architecture/11-scalability-and-distributed-state.md#warm-up)), Control-mode Clusters SHOULD declare per-Node ceilings c, below |
| PodDisruptionBudgets | One `ruralz-control` pod; for Nodes, one zone's share at minimum scale: a third of `minReplicas`, at least one (target) |
| Termination | `terminationGracePeriodSeconds` 45 for Nodes, whose `preStop` sleeps 5 s, per the [Drain timeline](02-zero-downtime-upgrades-and-hot-reload.md#drain-timeline-defaults), and 30 for `ruralz-control`, above its 10 s [leadership transfer](../architecture/04-control-plane-and-gitops.md#leadership-transfer) (target) |
| Pod security | Every pod meets the `restricted` Pod Security Standard ([source](https://kubernetes.io/docs/concepts/security/pod-security-standards/#restricted)): user, group and `fsGroup` 65532, a read-only root filesystem, no privilege escalation, no capability, seccomp `RuntimeDefault`. An entry of `nodes.sysctls` that the standard does not list takes the Nodes' pods out of it. A pod mounts a token of the Kubernetes API only when it uses one: the Jobs; `ruralz-control` with a CRD binding, or with an `enrollment.serviceAccounts[].caFile` under `/var/run/secrets/kubernetes.io/serviceaccount/`, which names the API server as the issuer; the Nodes with a `nodes.rbac` entry, or with `RURALZ_VAULT_AUTH` `kubernetes` in `<release>-nodes-env` |
| Dashboards and rules | One ConfigMap per file of the [Grafana dashboard pack](../architecture/10-observability.md#grafana-dashboard-pack), labeled for the sidecars that load them: `grafana_dashboard: "1"` ([source](https://github.com/kiwigrid/k8s-sidecar)) and `prometheus_rule: "1"`. The files of Ruralz Control, named `ruralz-control*`, come only with `control.enabled`. A rules file is a Prometheus rule file, whose content is also the `spec` of a `PrometheusRule` object |
| RBAC | Nodes: `get` and `watch` on the Secrets `nodes.rbac.secretNames` names, and `list` and `watch` on `endpointslices.discovery.k8s.io` through a Role in each namespace of `nodes.rbac.discoveryNamespaces`; nothing by default. `ruralz-control`: in each bound namespace, `list` and `watch` on `gateways`, `routes`, `upstreams`, `policies`, `plugins`, `consumers`, `aiproviders` and `aimodels` of `ruralz.io`, with `patch` on their status; with `crd.controlKinds`, a ClusterRole for the same on `environments` and `clusters`, which also, with any binding, holds `get` and `patch` on the ten CRDs by their names, where the leader names the conversion webhook; and two reads that default bindings grant every service account: of the service account issuer's discovery document and keys ([source](https://kubernetes.io/docs/tasks/configure-pod-container/configure-service-account/#service-account-issuer-discovery)), and of the API's own discovery documents ([source](https://kubernetes.io/docs/reference/access-authn-authz/rbac/#discovery-roles)), which name the [version that objects are stored in](../architecture/04-control-plane-and-gitops.md#crd-sources). The bootstrap and the replacement Job, in the release's namespace: `list` on pods; `create` on Secrets and ConfigMaps, which RBAC cannot limit to a name; `get` and `update` on `<release>-control-join` and `<release>-enrollment-pins`; and on the marker `get`, the bootstrap Job also `update`. The clean-up Job: `get` and `patch` on the ten CRDs by their names, and nothing else. None reads Secrets cluster-wide, and a credential is mounted, never read through the API |

The data volume is mounted at `/var/lib/ruralz`, and `RURALZ_DATA_DIR` is `/var/lib/ruralz/data` on it, a directory each process creates readable by its user alone, since `fsGroup` opens the volume's root to the pods' group.

*Figure 4: T4 in Control mode; dashed edges are off the request path.*

```mermaid
flowchart TB
    helm["Helm chart: oci://ghcr.io/ravindu-rev/charts/ruralz"]
    crds["ruralz-crds.yaml: CRDs of the group ruralz.io"]
    k8s["Kubernetes API"]
    git["Git repository"]
    clients["API clients"]
    subgraph sys["Namespace for Ruralz"]
        c0["ruralz-control ordinal 0: serves an empty volume at first install only"]
        cn["ruralz-control ordinals 1 and 2: init containers volume and join, then serve"]
        files["Operator's Secrets: files, admin credentials, environment"]
        bsec["Bootstrap Secret: one-time credential generated by the chart"]
        job["Bootstrap Job: fingerprint ConfigMap, join tokens, then install marker"]
        rjob["Replacement Job, run by a CronJob every minute: scoped API token, removes the lost replica, mints a join token"]
        cjob["Clean-up Job, a hook of helm uninstall"]
        jsec["Join Secret: one token per pod"]
        c90["Service 8090: REST API and Ruralz Console"]
        c91["Service 8091: L4 passthrough for the Control Stream"]
        c92["Headless Service 8092: Raft peers"]
        cwh["Conversion webhook Service 8093"]
        nst["StatefulSet of Nodes: Parallel, volume for RURALZ_DATA_DIR, zone spread"]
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
    files -.-> c0
    files -.->|"API token"| rjob
    bsec -.->|"process configuration at first serve"| c0
    bsec -.->|"credential"| job
    job -.->|"8090: GET /api/v1/trust, POST /api/v1/replicas"| c0
    rjob -.->|"8090: GET /api/v1/replicas, DELETE the lost one, POST a token"| c0
    job -.-> jsec
    rjob -.->|"after volume loss"| jsec
    jsec -.->|"join token"| cn
    job -.->|"server CA and trust root fingerprints"| sat
    cn -.->|"Join, then Raft"| c92
    c92 --> c0
    c90 --> c0
    c91 --> c0
    k8s -.->|"conversion requests"| cwh
    cwh --> c0
    c0 -.->|"CRD watch, bound namespaces only; issuer discovery and keys; the webhook's name in the CRDs"| k8s
    cjob -.->|"takes the webhook's name out of the CRDs"| k8s
    c0 -.->|"read Git objects"| git
    sat --> nst
    nst -.->|"Node dials 8091, Enroll with the projected token"| c91
    hpa -.->|"scale"| nst
    pdb -.-> nst
    clients --> nlb
    nlb --> nst
    nst --> ss
```

#### Chart Secrets and ConfigMaps

Every Secret the operator creates but `<release>-control-files` is optional: a pod starts without it, and the kubelet mounts it once it exists. The `ruralz-control` pods wait for the files their configuration names. A process refuses to start on a setting whose file is missing, so the chart sets the variable that names a file of an `-admin` Secret or of `<release>-nodes-files` only for a key that Secret holds when Helm runs: `helm upgrade` follows an added or removed key. A variable the chart sets takes precedence over the same one of an `-env` Secret, except a `RURALZ_ZONE` that `<release>-nodes-env` holds when Helm runs.

| Object | Written by | Holds |
|---|---|---|
| Secret `<release>-control-files` | The operator, required for replicas | At `/etc/ruralz/files` of the `ruralz-control` pods, the files `control.config` names: `key-encryption-key` and `trust-root.pem` by default, and those of Git, webhooks, registries, backups, the 8090 certificate and the connection to a Control Store in PostgreSQL |
| Secret `<release>-control-replacement` | The operator | `token`: the API token of the replacement Job, which alone mounts it. In a release of relays, Planned (M4: Multi-region), a token of the home Region, and `ca.crt`: the certificate authority of 8090 there |
| Secrets `<release>-control-admin` and `<release>-nodes-admin` | The operator | At `/etc/ruralz/admin` and `/etc/ruralzd/admin`, the [admin credentials](../architecture/08-security-and-identity.md#admin-ports) of 9902 and 9901: `token`, `metrics-token`, `tls.crt`, `tls.key` and `ca.crt`. Both ports accept a token only over TLS or from loopback, so a scraper of `/metrics` needs the certificate |
| Secrets `<release>-control-env` and `<release>-nodes-env` | The operator | Environment variables, such as `RURALZ_LOG_LEVEL` and, for Nodes, `RURALZ_SECRET_*` and `RURALZ_VAULT_*` |
| Secret `<release>-nodes-secrets` | The operator | At `/etc/ruralz`, the Nodes' `RURALZ_SECRET_ROOT`: the files `provider: file` references read |
| Secret `<release>-nodes-files` | The operator | At `/etc/ruralzd/files`: `state-store-mac-key` and, in file mode, `trust-policy.yaml`, `registry-auth.json` and, for a `nodes.config` that names it, a rendered `bundle.yaml`, which a Secret bounds to 1 MiB ([source](https://kubernetes.io/docs/concepts/configuration/secret/#restriction-data-size)) |
| Secret `<release>-control-bootstrap` | The chart | `credential`: the [bootstrap credential](../architecture/04-control-plane-and-gitops.md#bootstrap-credential), which an upgrade keeps |
| Secret `<release>-control-join`, none with the Control Store in PostgreSQL | The bootstrap and the replacement Job | Under each pod's name, its join token with the pod it was minted for |
| ConfigMap `<release>-enrollment-pins` | The same Jobs, or the operator where the release has neither | `serverCaSha256` and `trustRootSha256`: the fingerprints of the 8091 server CA and the trust root |
| ConfigMap `<release>-control-installed` | The bootstrap Job | The install marker: `installedAt` and, once every replica joined, `joined` |
| ConfigMap `<release>-control-relay-ids`, Planned (M4: Multi-region) | The replacement Job of a release of relays | Under each pod's name, the server ID of the relay on its volume, and those of the relays that were on it before, until the home Region removed them |

The last four are not the release's objects: like the volumes, they outlive an uninstall.

#### Install and replacement of replicas

The chart's helper, `ruralz-control-kube`, ships only in the `ruralz-control` image, which has no shell, beside `ruralz-control` and the `ruralz` CLI. It runs as the init containers `volume` and `join` of each `ruralz-control` pod and in the chart's Jobs, so replicas join without an operator.

| Step | Rule |
|---|---|
| `volume` | A data directory that holds a replica serves. An empty one serves only as the first replica of a deployment: ordinal 0, without the marker and with no other address of the headless Service answering on 8092; any other joins, as does one whose join did not complete. The container waits until every file exists that this start reads, creates the replica's 8090 key when the directory has none, and leaves its outcome with the SHA-256 fingerprint of the public key 8090 will serve in its termination message, which Kubernetes keeps in the pod's status |
| `join` | Ends at once for a replica that serves. Any other waits, its pod not ready, for the pod's token in the mounted `<release>-control-join` and redeems it as `ruralz control join` does ([Certificates and replica join](../architecture/04-control-plane-and-gitops.md#certificates-and-replica-join)). It uses no token within 1 minute of its expiry (target) and tries the same one again, after 1 s doubling to 30 s (target), while the leader is unreachable. A token the leader refuses ends the container with a failure and is never tried again: after its restart it waits for another, so each refused token costs one restart |
| Bootstrap Job | Waits for ordinal 0, reads `GET /api/v1/trust` with the bootstrap credential, writes the fingerprint ConfigMap, mints one join token per further ordinal at `POST /api/v1/replicas` into the Secret their pods mount, and writes the marker. It stays until every replica joined, minting again for a token that expired or was refused, and a restarted run continues where the objects stand. Once Ruralz Control refuses the credential, which expires 24 hours after the first `serve` (target), it fails naming the pods that still wait, which the replacement Job then completes |
| Replacement Job | Has nothing to do without the marker. Its API token, which an `admin` issues under Access without expiry, admits only `GET /api/v1/trust`, `GET` and `POST /api/v1/replicas` and `DELETE /api/v1/replicas/{serverId}`, the last without step-up ([Removing a voter](../architecture/04-control-plane-and-gitops.md#removing-a-voter)). Each run rewrites the fingerprint ConfigMap when Ruralz Control reports others, as after a rebuild. For each pod whose `volume` decided to join and whose token is absent, expired, refused or minted for an earlier pod, it finds the member or pending member at that pod's address, removes it, refused with `RZ-CP-019` for the leader or without a majority, and mints a token into the Secret. It never removes a member that reported to the leader after the pod's `volume` ended and within the last 30 s (target), which therefore runs. A pod that waits while the Job has no API token fails the run |

A Job sends no credential before it knows its peer. It lists the `ruralz-control` pods through the Kubernetes API, which it trusts, and dials 8090 of a pod that serves, at its address over TLS 1.3. It accepts the peer only when its certificate's public key has the fingerprint that pod's `volume` reported, or when its chain ends in the server CA of the fingerprint ConfigMap: a renewal changes the key and keeps the CA, a rebuild changes the CA. Any replica answers, since followers forward, and Ruralz Control audits each token it mints and each removal.

#### Control Store in PostgreSQL

With `control.config.controlStore.driver` `postgres`, Planned (M4: Multi-region), the replicas keep their Control Store in a [database](../architecture/04-control-plane-and-gitops.md#control-store-in-postgresql) that the operator runs, and none joins:

```yaml
control:
  replicas: 2
  config:
    controlStore:
      driver: postgres
      postgres:
        urlFile: /etc/ruralz/files/control-store-url
```

The key `control-store-url` of `<release>-control-files` holds the connection string, and another key the CA that it names, as in `postgresql://ruralz:PASSWORD@db.example.com/ruralz?sslmode=verify-full&sslrootcert=/etc/ruralz/files/control-store-ca.pem`. [A Control Store in PostgreSQL](04-high-availability-and-disaster-recovery.md#a-control-store-in-postgresql) says what the database needs. The chart then differs in these parts:

| Part | Rule |
|---|---|
| Pods | Each serves, from an empty volume too, so there is no init container `join`. They have the port 8092 for the relays of other Regions alone, behind the Service `<release>-control-relays`. `volume` waits for the same files. Without the install marker any pod may be the one that begins the deployment, so each waits for those of a first `serve` too. The volume holds the identity of the replica, its keys and its copy of the content |
| Service `<release>-control-peers` | Has no port. It gives the pods the names that they advertise, by which their certificates and the list of replicas know them |
| Bootstrap Job | Writes the fingerprint ConfigMap and the marker, and mints nothing |
| Replacement Job | A pod that lost its volume serves as a new replica at once. The Job removes the one that the pod ran before, which [finalize](../architecture/04-control-plane-and-gitops.md#finalizing-an-upgrade) would wait for: a member that was silent for 30 s (target) while another one reports from the same address. Its API token admits `GET /api/v1/trust`, `GET /api/v1/replicas` and `DELETE /api/v1/replicas/{serverId}` |
| RBAC | Neither Job has a right to a Secret |

A release changes its driver by a backup and a restore ([Changing the Control Store driver](04-high-availability-and-disaster-recovery.md#changing-the-control-store-driver)): a replica refuses the volume of one with the other driver, and says so.

#### A release of relays

With `control.role` `relay`, Planned (M4: Multi-region), a release belongs to another Region than the replicas. Its `ruralz-control` pods are read-only [relays](../architecture/04-control-plane-and-gitops.md#multi-cluster-and-multi-region-sync): they have no Control Store and no key of the deployment, and pass on to the release's Nodes what a replica of the home Region sends them. [T9](#a-second-region-with-the-chart) has the steps of an install and a complete example of the values. The objects have the names that they have in a release of replicas, and the chart differs in these parts:

| Part | Rule |
|---|---|
| Objects | There is no Service for 8090, 8092 or 8093, no bootstrap Job with its Secret and the install marker, no conversion webhook, no CRD binding, no right for either, and no clean-up Job. Without `control.relay.home.api` there is no replacement Job |
| Pods | Two by default, which serve 8091 and 9902 alone. One is allowed, as in a staging Region: while it is replaced no Node there gets a change or a revocation, and none enrolls, unless the Nodes have a second address |
| `control.config` | Holds `relay`, `registries`, `enrollment.serviceAccounts` and `telemetry` alone, and the chart adds nothing to it. `relay.peers` is required: replicas of the home Region, or a load balancer before them, by names that resolve here. `<release>-control-files` is optional, and no key of the deployment belongs there |
| Address | Each relay advertises the one that the Nodes dial, and its certificate names it. A relay keeps the address that it joined with |
| `volume` | A data directory that holds a relay serves, and any other joins, whatever its ordinal |
| `join` | Redeems the token at the addresses of `relay.peers` in turn, and not at the peer that the token names, which is a name of the home Region's Kubernetes cluster. It waits for a token that admits a relay and names every Cluster of `relay.clusters` |
| Replacement Job | Calls the home Region, as below. It has no marker to wait for, so that an install needs no step of a person once its Secret exists |
| Dashboards and rules | Those of Ruralz Control hold only the panels and the alerts whose metrics a relay has |
| RBAC | The replacement Job has `get` and `update` on `<release>-control-relay-ids` in place of the marker |

The volume of one role does not serve the other. A pod that finds one of the other role ends with a message that names both roles and the claim, and nothing on the volume changes: set `control.role` back, or delete the claim and then the pod, which gets an empty one. The volume of a replica may hold the only copy of what the deployment committed.

Each run of the replacement Job takes these steps at the address of `control.relay.home.api`:

1. It writes down in `<release>-control-relay-ids` which relay the volume of each pod holds, as `volume` and `join` reported it.
2. It writes the fingerprints that `GET /api/v1/trust` reports into the fingerprint ConfigMap, for which the Nodes wait.
3. It removes each relay that a volume held before, once the pod reported another one or an empty volume. One that reported to the home Region after that, and within the last 30 s (target), still runs: it stays on record, and the run fails and names it.
4. It mints a join token for the Clusters of `relay.clusters` for each pod that waits without one that it can use.

The Job speaks TLS 1.3 with a server whose certificate names the host of that address and comes from the `ca.crt` of its Secret, follows no redirect, and sends the API token to nobody else. Without the Secret a run fails only while a pod waits, and names the Secret and both of its keys.

Relays of other releases are on record beside those of this one, and the relays of one release share an address. The Job therefore goes by the server IDs that it wrote down, and removes no other relay. A silent one at the release's address that it never wrote down stays on record, and each run names it in its log, from 2 minutes (target) after it joined: a join whose answer was lost leaves such a relay, as does a ConfigMap that somebody deleted. When no release runs it, an `admin` of the home Region removes it with `DELETE /api/v1/replicas/{serverId}`. Until then [finalize](../architecture/04-control-plane-and-gitops.md#finalizing-an-upgrade) waits for it.

An `admin` of the home Region issues the API token without expiry, for `GET /api/v1/trust`, `GET` and `POST /api/v1/replicas` and `DELETE /api/v1/replicas/{serverId}`, as for the home Region's own Job. The REST API has no narrower right: who holds the token can also mint the join token of a replica and remove a voter ([Removing a voter](../architecture/04-control-plane-and-gitops.md#removing-a-voter)). So keep everybody else out of the release's namespace. Or leave `control.relay.home.api` empty: an `admin` then gives the pods their tokens and the Nodes their fingerprints with the commands of the release's notes.

#### Operating a release

| Operation | Steps |
|---|---|
| Install | Check the chart by the digest that the release notes name, with their verification steps, and apply the release's `ruralz-crds.yaml` when Ruralz Control is to read CRDs ([Release artifacts](../engineering/04-release-versioning-and-compatibility.md#release-artifacts)). Create `<release>-control-files`, then run `helm install <release> oci://ghcr.io/ravindu-rev/charts/ruralz@sha256:<digest>`. Within 24 hours (target), create the [first administrators](#control-mode-bootstrap) with the credential of `<release>-control-bootstrap`; the `admin` then issues the replacement Job's token, which goes into `<release>-control-replacement`. Nodes become ready with their first delivery, so `--wait` waits for that too. Relays, Planned (M4: Multi-region), need none of these Secrets ([A second Region with the chart](#a-second-region-with-the-chart)) |
| Upgrade | Ruralz Control first ([Upgrade order](../engineering/04-release-versioning-and-compatibility.md#upgrade-order)): apply the release's `ruralz-crds.yaml`, unless it [waits for the replicas](../engineering/04-release-versioning-and-compatibility.md#release-artifacts), as one that adds a served version does, pin `nodes.image.tag` to the running version, set `control.partition` to `control.replicas` and lower it one ordinal at a time. Each step moves leadership off the pod it replaces, by its SIGTERM or before it with `POST /api/v1/replicas/{serverId}/transfer`, and ends once the new pod is ready on 9902 and caught up in Raft. After finalize, apply a `ruralz-crds.yaml` that waited, then set `nodes.image.tag` to the new version. A release of relays, Planned (M4: Multi-region), follows once every replica of the home Region runs the new version, by the same `control.partition`. Finalize waits for its relays, and its Nodes wait for finalize, so it pins its own `nodes.image.tag` until then |
| Serve HTTP/3 | Set `nodes.http3` before the Bundle sets `http3: true`, so that no client learns of a port the Service lacks. Add the UDP port with `helm upgrade --server-side=true` of Helm 4: a client-side merge, the only one of Helm 3 and what Helm 4 keeps to for a release Helm 3 installed ([source](https://helm.sh/docs/helm/helm_upgrade/)), knows the ports of a Service by their number alone, so it keeps TCP 8443 and adds no UDP port |
| Change a Secret | The kubelet renews the mounted files by itself. A value that is read only at start, an environment variable included, takes `kubectl rollout restart`. A key added to an `-admin`, `-files` or `-env` Secret, or removed from it, takes `helm upgrade`, as what the chart sets in the pods depends on it |
| Grow or shrink Ruralz Control | A larger `control.replicas` adds pods that join through the replacement Job. Before a smaller one, an `admin` removes the voters of the highest ordinals; their PersistentVolumeClaims are deleted after it. With the Control Store in PostgreSQL the new pods serve without the Job |
| Grow or shrink the relays, Planned (M4: Multi-region) | A larger `control.replicas` adds pods that join through the replacement Job. A smaller one takes the pods of the highest ordinals, and their relays stay on record: an `admin` of the home Region removes those that `<release>-control-relay-ids` names for these pods with `DELETE /api/v1/replicas/{serverId}`, and their PersistentVolumeClaims are deleted after it |
| Serve another Cluster with the relays, Planned (M4: Multi-region) | By [these steps](#another-cluster-for-the-relays-of-a-region), which replace no pod: an `admin` of the home Region gives the Cluster to each relay that `<release>-control-relay-ids` names, with `ruralz control allow`, and then `helm upgrade` adds it to `control.config.relay.clusters`. To take one away, the upgrade comes first. In the other order a relay that runs goes on with the Clusters that both name and applies the file once it fits, and one that starts is not ready until then; the log of the one and `/readyz` of the other name the Cluster ([The Clusters of a relay](../architecture/04-control-plane-and-gitops.md#the-clusters-of-a-relay)) |
| Change `control.relay.advertise`, Planned (M4: Multi-region) | A relay refuses to start with another address than the one that it joined with. `helm upgrade` replaces the pod of the highest ordinal, which then does not become ready, and the others serve on. Delete its claim and the pod, and it joins anew under the new address; the update goes on to the next pod, which takes the same. The Nodes' pods are replaced meanwhile and dial the new address, so its name leads to the relays before the upgrade |
| Resize a volume | Resize each PersistentVolumeClaim, delete the StatefulSet with `kubectl delete --cascade=orphan`, which keeps its pods, and run `helm upgrade` with the new size, which creates it again |
| Start over | A new deployment needs empty volumes and no marker. With the Nodes kept, scale the StatefulSet `<release>-control` to zero, delete its PersistentVolumeClaims, the bootstrap Job with its Secret, and what the Jobs wrote, the objects labeled `app.kubernetes.io/managed-by=ruralz-control-kube`, then run `helm upgrade`, which creates what is missing and restores the scale; a [rebuild from Git](04-high-availability-and-disaster-recovery.md#ruralz-control-rebuild-from-git) also sets `control.config.bootstrap.restoreHold`. Without the Nodes, uninstall the release, then delete its claims and what the Jobs wrote. Either way the replacement Job needs an API token of the new deployment. A Control Store in PostgreSQL is emptied too, with `DROP SCHEMA ruralz CASCADE` while no replica runs. The relays of other Regions, Planned (M4: Multi-region), join the new deployment as after a restore |
| Restore a backup | Scale the StatefulSet `<release>-control` to zero, delete its PersistentVolumeClaims, create ordinal 0's again, `data-<release>-control-0`, and run [`ruralz control restore`](04-high-availability-and-disaster-recovery.md#region-loss) in a pod with the image, user, configuration and files of the replicas' pods that mounts the claim at `/var/lib/ruralz`, with `--data-dir /var/lib/ruralz/data` and ordinal 0's advertised address. The pod has none of the release's labels, by which its Services and Jobs find their pods, and reads the backup, its key and the signed documents from a volume of their own, since the image has no `tar` for `kubectl cp` ([source](https://kubernetes.io/docs/reference/kubectl/generated/kubectl_cp/)). The log of the pod that ran `--prepare` holds its documents, beside the line that names the online key. After `helm upgrade`, which restores the scale, ordinal 0 serves the restored Control Store, and the others join through the replacement Job once `<release>-control-replacement` holds a new API token, since a restore invalidates the old one. With the Control Store in PostgreSQL the pod of the restore also reaches the database, which has none yet, and the other replicas serve without a token. In a namespace that never held the release, create the marker with `joined` set to `true` before `helm install`, so no replica starts a deployment of its own. A restore also drops every relay, Planned (M4: Multi-region): put a new API token into `<release>-control-replacement` of each release of relays, with the `ca.crt` when that changed, and delete there the claim and the pod of one relay after the other, which then joins anew |
| Uninstall and keep the CRDs | CRDs of several versions still name the webhook of the release that is gone. Until they do not, the API server gives an object only in the version it is stored in. `kubectl`, which reads the newest version by default, fails for a kind with an object that is still stored in an earlier one, and so does the deletion of that object's namespace. `helm uninstall` therefore ends with the clean-up Job, which takes the webhook out of each of the ten CRDs that names the Service of the release, and leaves one that names another webhook, as that of another release, as it is. It tries again for up to a minute a run (target). When `helm uninstall` reports that the Job failed, `kubectl logs job/<release>-control-cleanup` says why. The operator does what the Job does with `kubectl replace -f ruralz-crds.yaml`, the file of the same release: after a failure, with `control.cleanupJob` `false` or `helm uninstall --no-hooks`, when the release had lost its last CRD binding before, and when its namespace was deleted in place of the release. Another release that reads objects in the cluster names its own webhook within 1 minute of the Job, and without the Job once the other's has not answered for 3 minutes (target) |
| Uninstall relays, Planned (M4: Multi-region) | The volumes stay, and the home Region keeps the relays on record, where each has one of the places for relays and finalize waits for it. An `admin` of the home Region removes each with `DELETE /api/v1/replicas/{serverId}`, by the server IDs in `<release>-control-relay-ids`, which outlives the release; without the Job the pods' status names them while they run. Then delete the PersistentVolumeClaims and what the Job wrote, with the commands of the release's notes |
| Render without cluster access | `helm template`, and a GitOps tool that renders with it, cannot see what the cluster holds ([source](https://helm.sh/docs/chart_template_guide/functions_and_pipelines/#using-the-lookup-function)). Each rendering makes another bootstrap credential, so from the first sync on the tool keeps the live `data` of `<release>-control-bootstrap`, in Argo CD with `ignoreDifferences` and the sync option `RespectIgnoreDifferences=true` ([source](https://argo-cd.readthedocs.io/en/stable/user-guide/sync-options/)). The variables that name the files of the `-admin` Secrets and of `<release>-nodes-files` go into the `-env` Secrets. Three things need a rendering with cluster access: admin TLS, which changes the probes; `RURALZ_VAULT_AUTH` `kubernetes` without a `nodes.rbac` entry, which needs the API token; and a `RURALZ_ZONE` in `<release>-nodes-env`, which the zone label otherwise overrides. The rendering holds the clean-up Job too, which only an uninstall may run: Argo CD does so as its `PostDelete` hook ([source](https://argo-cd.readthedocs.io/en/stable/user-guide/helm/#helm-hooks)), and what goes to `kubectl apply` is rendered with `--no-hooks` |

#### Per-Node ceilings

Declared ceilings bind healthy admission too (pack 8.8): pick c per limit between the bounds below, at least one token per window, and declare `requests` / `maxReplicas` only where that under-admission is acceptable, else narrow the HPA range to `minReplicas` / `maxReplicas` ≥ 0.5. A declared cap on the derived ceiling: OQ-deployment-topologies-22.

```text
Healthy Cell              each request first takes a local token at c: admits ≤ min(requests, N_serving × c)
                          per window; a client pinned to one Node gets c                                (target)
c = requests / N_max      fail-open ≤ requests; healthy ≥ N_min / N_max × requests, 20% at 6 of 30   (target)
c = 2 × requests / N_min  healthy exact; fail-open ≤ 2 × N_max / N_min × requests, 10 × at 6 of 30   (target)
Zone loss, 2 of 6 pods    4 survivors at x% CPU; HPA ratio 4x / (6 × 53%) > 1.1 only once x > 87.5%   (hypothesis)
```

#### CRD sources

Each Environment, whose Clusters share one Revision, has one primary source from [process configuration](../architecture/04-control-plane-and-gitops.md#process-configuration): a Bundle path in Git, or one bound namespace whose CRD objects are assembled into a Bundle; `ruralz bundle push` is an audited Drift exception ([other sources](../architecture/04-control-plane-and-gitops.md#ruralz-console-write-back-and-other-sources)). A namespace source is a normal source: each quiet object set builds the Environment's Revision, recorded with the object set's digest where a Git source records a commit, and promotes through `promotion.from` and `requireApproval` with the same gates and audit as a commit, so it never shows as Git divergence Drift ([CRD sources](../architecture/04-control-plane-and-gitops.md#crd-sources)).

CRD kinds keep the Bundle kind names and join category `ruralz`, with short names `rz` plus the lower-case kind (`rzroute`, `rzaimodel`), except `rzgw` and `rzenv`. Reads of an object in a version that it is not stored in fail while every `ruralz-control` replica is down ([Conversion webhook](../architecture/04-control-plane-and-gitops.md#conversion-webhook)). `kubectl` reads the newest version by default, `ruralz.io/v1beta1`, which objects are also stored in, and the earlier one by its name, as in `kubectl get routes.v1alpha1.ruralz.io`. An object that was last written under the CRDs of release `0.5.0` is still stored in `ruralz.io/v1alpha1`.

### T5 and T6: VMs with systemd and edge sites

**T5.** One `ruralzd` service per VM keeps `${RURALZ_DATA_DIR}` on local disk; two per network namespace: Not planned ([listeners](../architecture/11-scalability-and-distributed-state.md#so_reuseport-and-listeners)). Linux `ruralzd` archives ship these files of `deploy/systemd/`:

| File | Contents |
|---|---|
| `ruralzd.service` | `Type=notify`, `NotifyAccess=all`, user and group `ruralz`; data directory `/var/lib/ruralz` (`StateDirectory=`, mode 0700); settings from `/etc/ruralzd/ruralzd.env`; the admin token is the file `/etc/ruralzd/admin-token`, mode 0640 with group `ruralz`, outside `RURALZ_SECRET_ROOT`, never a systemd credential, which systemd hides from `ExecReload` processes and so from a handover successor; `ExecReload` runs the helper on `/usr/local/bin/ruralzd`; `TimeoutStartSec=90`, which reloads share, above the helper's wait; `TimeoutStopSec=40`; `KillMode=control-group`; `Restart=on-failure`, so a crash or SIGKILL boots Last-Known-Good; `WatchdogSec=30s` (target), which `ruralzd` answers with `WATCHDOG=1` ([Handover under systemd](02-zero-downtime-upgrades-and-hot-reload.md#handover-under-systemd)); `LimitNOFILE=65536`, above the connection ceilings ([Bounded resources](../architecture/03-data-plane.md#bounded-resources)); hardening: no new privileges, only `CAP_NET_BIND_SERVICE`, `ProtectSystem=strict` with writes only to the data directory, and the kernel, device and namespace protections; systemd 247 or newer |
| `ruralzd-handover` | `ruralzd-handover BINARY [TIMEOUT_SECONDS]`: starts `BINARY` in the unit's cgroup with the unit's environment; exits 0 once `holder.json` names it (it reads only `pid`), 1 if it exits first, and after 75 s (target) stops it with SIGTERM, then SIGKILL 10 s later, and exits 1; a usage error exits 2. It checks every 0.2 s and counts those sleeps, so a clock step never shortens the wait |
| `ruralzd.sysusers` | The sysusers.d entry for `/etc/sysusers.d/ruralzd.conf`: `systemd-sysusers` creates the system user and group `ruralz`, with an automatic system ID, home `/var/lib/ruralz` and no login shell |
| `ruralzd.env`, `99-ruralzd.conf` | Example `EnvironmentFile` for `/etc/ruralzd/ruralzd.env`, mode 0600: `RURALZ_CONFIG`, and commented out every other [process setting](../_meta/foundation-pack.md#2-canonical-names) a Node on a VM may need; kernel settings for `/etc/sysctl.d/`: `net.ipv4.tcp_migrate_req = 1`, and `net.core.rmem_max` and `net.core.wmem_max` of 7 MiB (target) for the UDP buffers of [HTTP/3](#network-and-ports) |

The binary and the helper install as `/usr/local/bin/ruralzd` and `/usr/local/bin/ruralzd-handover`, `systemd-sysusers` creates the user from the sysusers.d entry, and the admin token file then takes the group `ruralz`. `systemctl reload ruralzd` after replacing the binary runs the [handover](02-zero-downtime-upgrades-and-hot-reload.md#handover-under-systemd); `systemctl stop` Drains both processes during one, so `TimeoutStopSec` MUST exceed the 30 s exit bound (target) ([Drain timeline](02-zero-downtime-upgrades-and-hot-reload.md#drain-timeline-defaults)).

Set `GOMEMLIMIT` in `ruralzd.env` ([Capacity planning](03-capacity-planning.md#formulas)). The unit has no memory limit that `ruralzd` could take it from, and one that a drop-in adds with `MemoryMax=` has to have room for both processes of a handover, which is too much for one of them.

In Control mode `ruralzd.env` names Ruralz Control and the Enrollment token instead of a Bundle directory, `RURALZ_CONFIG=ruralz-control://HOST:8091` and `RURALZ_ENROLLMENT_TOKEN_FILE`, whose file takes mode 0640 with group `ruralz` outside `RURALZ_SECRET_ROOT` ([Node process configuration](../architecture/04-control-plane-and-gitops.md#node-process-configuration)); the unit, the handover and the stop are the same.

Ruralz Control replicas run on VMs too, one per host, alone or beside a Node. Linux `ruralz-control` archives ship the replica's files of `deploy/systemd/`:

| File | Contents |
|---|---|
| `ruralz-control.service` | `Type=notify`; user and group `ruralz-control` and data directory `/var/lib/ruralz-control` (`StateDirectory=`, mode 0700), both apart from a Node's, so a `ruralzd` on the same host never reads the Control Store or its keys; settings from `/etc/ruralz-control/ruralz-control.env`, the [process configuration](../architecture/04-control-plane-and-gitops.md#process-configuration) `/etc/ruralz-control/ruralz-control.yaml` and the admin token `/etc/ruralz-control/admin-token`, mode 0640 with group `ruralz-control`; `ExecReload` sends the SIGHUP that reads the process configuration again; `TimeoutStartSec=90`; `TimeoutStopSec=30`, above the 10 s a leader may take to hand over and the 5 s its ports take to close (target); `KillMode=control-group`; `Restart=on-failure`, so a crash or SIGKILL restarts the replica on its Control Store; `WatchdogSec=30s` (target), which `ruralz-control` answers with `WATCHDOG=1` ([Readiness on port 9902](../architecture/04-control-plane-and-gitops.md#readiness-on-port-9902)); `LimitNOFILE=65536`, for a connection per Node beside the REST API, the peers and the Control Store's files; the hardening of `ruralzd.service` with no capability at all, since every port is above 1023; systemd 247 or newer |
| `ruralz-control.sysusers` | The sysusers.d entry for `/etc/sysusers.d/ruralz-control.conf`: the system user and group `ruralz-control`, with an automatic system ID, home `/var/lib/ruralz-control` and no login shell |
| `ruralz-control.env` | Example `EnvironmentFile` for `/etc/ruralz-control/ruralz-control.env`: `RURALZ_ADVERTISE`, which the first replica needs when it first starts, and the optional settings |

The binary installs as `/usr/local/bin/ruralz-control`, and the process configuration and every file it names take the group `ruralz-control`. The first replica creates its Control Store when it first starts. A replica that joins one, and a restore, fill the data directory before that, as the service's user, since the files `ruralz control join` and `ruralz control restore` write there are for their owner alone. With the Control Store in PostgreSQL, Planned (M4: Multi-region), no replica joins: each starts on an empty data directory, with its own `RURALZ_ADVERTISE`. A regional relay, Planned (M4: Multi-region), runs from the same files and joins like a replica ([A second Region on VMs](#a-second-region-on-vms)).

```bash
install -d -o ruralz-control -g ruralz-control -m 0700 /var/lib/ruralz-control
runuser -u ruralz-control -- ruralz control join --data-dir /var/lib/ruralz-control \
  --advertise control-2.example.internal:8092 --join-token-file /etc/ruralz-control/join-token
systemctl enable --now ruralz-control
```

The unit has no memory limit. Give it one with a drop-in that sets `MemoryMax=`, of which `ruralz-control` takes 90% (target) for the Go runtime at start, or set `GOMEMLIMIT` in `ruralz-control.env` ([Capacity planning](03-capacity-planning.md#formulas)).

`systemctl reload ruralz-control` applies a changed process configuration, as the file's change does by itself. `systemctl stop` and `systemctl restart` send SIGTERM, on which a leader hands its leadership over before its ports close; an upgrade replaces the binary and restarts one replica at a time ([Control plane upgrades](02-zero-downtime-upgrades-and-hot-reload.md#control-plane-upgrades)).

**T6.** A multi-Node site needs a local `redis` State Store; one Node MAY use `memory`. Nodes pull signed Revisions from a site mirror by default, verifying offline, or in Control mode dial 8091 when the uplink allows; where a Plugin's `spec.image` names a mirror that CI does not reach, CI pushes with `--offline` and the Nodes alone check the Plugin; certificates live 30 days (target), so a Node offline longer re-enrolls in the background on its return, with a fresh token, and a restarted detached Node keeps the revocations persisted in its data directory (pack 8.11).

Clusters of one Environment promote one at a time (OQ-control-plane-and-gitops-4), so one site stops the rest: a site whose uplink is lost mid-Rollout holds its Rollout `paused`, and one that is away when its turn comes `pending`, each until half of its Nodes are back ([Rollout plan, batches and gates](../architecture/04-control-plane-and-gitops.md#rollout-plan-batches-and-gates)); a canary gate under 200 requests (target) pauses. `ruralz rollout resume` goes on without a site that is away: a pending Rollout completes, and the site's Nodes take the Revision on their return, without a canary, while a batch already sent fails and stops the promotion until an `operator` retries it. Intermittent or low-traffic sites, and Environments above 50 sites (hypothesis), SHOULD use file mode or several Environments (OQ-deployment-topologies-4):

```text
Per canary Cluster   canary.bake + 3 batches × max(30 s, 3 × 15 s heartbeats) = bake + 135 s, plus ACKs (target)
500 sites            500 × (15 min + 135 s) = 500 × 17.25 min ≈ 6 days                          (hypothesis)
```

### T7 and T8: per-team and multi-cluster

**T7.** A Bundle has one Gateway, so a team needing its own blast radius or pace needs its own Bundle and Clusters, under its own or a shared Ruralz Control. A shared one serves several Bundles through its [process configuration](../architecture/04-control-plane-and-gitops.md#process-configuration): `git.url`, `git.branch` and `git.credentialsFile` keep the repository holding `control/` and, in `bundle/`, the default Bundle; each `git.bundles[]` entry binds its `environments[]` to the Bundle in `directory` of the repository at `url` and `branch`, with a `credentialsFile`, `knownHostsFile` and `caFile` of its own; and `webhooks[].source` names any of these repositories. RBAC binds each team's roles per Environment. Teams may instead share one Bundle with per-directory code owners and RBAC per Environment and Cluster.

**T8.** With `promotion.from: staging`, a commit reaches `prod` only after its `staging` Revision reached `complete` (pack 8.1). A Cell splits at whichever [Cell sizing](../architecture/11-scalability-and-distributed-state.md#cell-sizing) ceiling in [Sizing defaults](#sizing-defaults) saturates first.

### T9: multi-region with Cells

Each Region's Nodes resolve their own `stateStore.url` through `secretRef`, so Regions share one Revision and no request crosses Regions to a State Store (pack 8.13). Raft voters SHOULD share the home Region. In each other Region at least two [relays](../architecture/04-control-plane-and-gitops.md#the-regional-relay), Planned (M4: Multi-region), serve the Nodes: read-only, without a key of the deployment, and fed from 8092 of the home Region with the state of their Clusters alone. Each of those Nodes SHOULD name the relays of its Region and then the home Region's Ruralz Control in `RURALZ_CONFIG`: it turns to that [second address](../architecture/04-control-plane-and-gitops.md#a-second-address) 5 to 7 minutes (target) after it lost the relays, goes back once they serve again, and without one stays detached meanwhile. Without relays the Nodes of every Region dial the home Region. The home Region's replicas are sized for the Nodes of every Region ([Sizing defaults](#sizing-defaults)), so they have room for them.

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
        rly1["Relay 1, zone a, Planned (M4: Multi-region)"]
        rly2["Relay 2, zone b, Planned (M4: Multi-region)"]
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
    nb1 -.->|"second address, while both relays are lost"| ctl
    rly1 -.->|"relay feed on 8092"| ctl
    rly2 -.-> ctl
```

#### A second Region on VMs

Planned (M4: Multi-region). These steps add the Region `us-east-1`, with the Cluster `prod-us-east`, to a deployment on [VMs](#t5-and-t6-vms-with-systemd-and-edge-sites):

1. **Open the home Region** to the networks of the new one: 8092 of the replicas for the relays, and 8091 for the Nodes while no relay serves them. The relays reach 8092 at the address that each replica advertises, or through one load balancer that passes TCP through to all of them.
2. **Define the Cluster.** Commit `prod-us-east` to `control/clusters.yaml`, as a join token names only Clusters that are defined.
3. **Mint a join token for each relay.** An `admin` sends `POST /api/v1/replicas` with the body `{"role": "relay", "clusters": ["prod-us-east"]}`, or fills in the form under Settings in Ruralz Console. Each token works once, within 1 hour (target).
4. **Join and start each relay** on a host of its own, which holds the files of a replica but no `RURALZ_ADVERTISE` and no key of the deployment. `--advertise` names the address of 8091 that the Nodes dial, which the relays of the Region share behind one load balancer:

   ```bash
   install -d -o ruralz-control -g ruralz-control -m 0700 /var/lib/ruralz-control
   runuser -u ruralz-control -- ruralz control join --data-dir /var/lib/ruralz-control \
     --peer control-relays.example.internal:8092 \
     --advertise relays.us-east.example.internal:8091 \
     --join-token-file /etc/ruralz-control/join-token
   systemctl enable --now ruralz-control
   ```

   `ruralz-control.yaml` of a relay MAY be empty. Beside `enrollment.serviceAccounts[]` and `telemetry` it holds the replicas that the relay dials, where not each can be reached by the address that it advertises, and the registries from which it pulls the Plugins of its Nodes:

   ```yaml
   relay:
     peers: [control-relays.example.internal:8092]
   registries:
     - host: registry.example.com
       credentialsFile: /etc/ruralz-control/registry-auth.json
   ```

5. **Enroll the Nodes** with `RURALZ_CONFIG=ruralz-control://relays.us-east.example.internal:8091,control.example.internal:8091` and the tokens of `ruralz node token --cluster prod-us-east`.
6. **Look at the result.** A relay is ready on 9902 once it has the state of its Clusters and its certificate. `GET /api/v1/replicas` lists the relays with their Clusters and their newest reports, and `ruralz node list --cluster prod-us-east` the Nodes. Then the geo DNS may send them clients.

Another Cluster for these relays takes no new join: an `admin` names all Clusters of each relay with `ruralz control allow SERVER_ID CLUSTER...`, and where `ruralz-control.yaml` has `relay.clusters[]` the Cluster goes in there after that ([The Clusters of a relay](../architecture/04-control-plane-and-gitops.md#the-clusters-of-a-relay)).

#### A second Region with the chart

Planned (M4: Multi-region). On Kubernetes one release in the home Region runs the replicas, and one in each other Region its relays and its Nodes ([A release of relays](#a-release-of-relays)). These steps add the Region `us-east-1`, with the Cluster `prod-us-east`, to a deployment whose home release is `edge` in the namespace `ruralz`. The new release has the same two names in the Kubernetes cluster of its own Region:

1. **Open the home Region.** Put a load balancer before each of three Services of the home release, by a name that resolves in the new Region, and let in the networks of that Region alone:

   | Service | Who connects | The load balancer |
   |---|---|---|
   | `edge-control-relays`, 8092 | The relays | Passes TCP through, since both ends show certificates of the deployment |
   | `edge-control-stream`, 8091 | The Nodes, while no relay serves them | The same |
   | `edge-control-api`, 8090 | The replacement Job of the new release | Leads to a certificate that names its address: it passes TCP through to that of `api.tlsCertFile`, or ends TLS with one, as an Ingress does |

2. **Define the Cluster and admit its Nodes.** Commit `prod-us-east` to `control/clusters.yaml`, and give the home release the entry of `enrollment.serviceAccounts` below beside that of its own Nodes. A relay verifies the token of a Node by its own entry, and the leader enrolls only a Cluster, an issuer and a subject that one of its entries has too.
3. **Create the Secrets.** An `admin` of the home Region issues the API token of the [replacement Job](#a-release-of-relays). It goes into the new namespace with the certificate authority of 8090, and the credentials for the registry of the Plugins go there too:

   ```bash
   kubectl create namespace ruralz
   kubectl -n ruralz create secret generic edge-control-replacement \
     --from-file=token=api-token --from-file=ca.crt=api-ca.pem
   kubectl -n ruralz create secret generic edge-control-files --from-file=registry-auth.json
   ```

4. **Install** the chart of the version that the home Region runs, with `helm install edge oci://ghcr.io/ravindu-rev/charts/ruralz@sha256:<digest> --namespace ruralz --values us-east-1.yaml`. These are all the values that the Region needs:

   ```yaml
   control:
     role: relay
     relay:
       home:
         api: https://control.shop.example:8090
         stream: control-stream.shop.example:8091
     config:
       relay:
         peers: [control-relays.shop.example:8092]
         clusters: [prod-us-east]
       registries:
         - host: registry.shop.example
           credentialsFile: /etc/ruralz/files/registry-auth.json
       enrollment:
         serviceAccounts:
           - cluster: prod-us-east
             issuer: https://oidc.example.com/clusters/us-east
             audience: ruralz-control
             subjects: [ruralz/edge-nodes]   # release edge in namespace ruralz
   nodes:
     region: us-east-1
   ```

5. **Look at the result.** Within a minute (target) the Job gives each relay its token. A relay joins, and is ready once it has the state of its Clusters; the Nodes enroll through it, and are ready with their first delivery. `GET /api/v1/replicas` of the home Region lists the relays with their Clusters and their last reports, and `ruralz node list --cluster prod-us-east` the Nodes. Then the geo DNS may send them clients.

#### Another Cluster for the relays of a Region

Planned (M4: Multi-region). Relays take on another Cluster while they run: none joins again, no pod is replaced, and no Node loses its Control Stream. These steps add the Cluster `prod-us-east-b` to the relays of [the Region above](#a-second-region-with-the-chart). The Nodes of a release belong to one Cluster, so those of the new one are a release of their own, `edge-b`, in the same namespace:

1. **Define the Cluster and admit its Nodes** in the home Region. Commit `prod-us-east-b` to `control/clusters.yaml`, and add this entry to `enrollment.serviceAccounts` of the home release, whose replicas apply it at once:

   ```yaml
   - cluster: prod-us-east-b
     issuer: https://oidc.example.com/clusters/us-east
     audience: ruralz-control
     subjects: [ruralz/edge-b-nodes]   # release edge-b in namespace ruralz
   ```

2. **Give the Cluster to each relay.** An `admin` of the home Region does so for every server ID in the ConfigMap `edge-control-relay-ids`, and names all the Clusters that the relay may serve from then on:

   ```bash
   ruralz control allow SERVER_ID prod-us-east prod-us-east-b
   ```

3. **Upgrade the release of the relays** with the Cluster in `relay.clusters` and the same entry in `enrollment.serviceAccounts`, each beside the one that is there. The upgrade changes the process configuration and the arguments of the replacement Job alone. Each relay reads the file once the kubelet has written it into the pod, and serves the Cluster as soon as it has the state of it.
4. **Install the Nodes** with these values, and write the fingerprints of `edge-enrollment-pins` into `edge-b-enrollment-pins` with the command of the notes:

   ```yaml
   control:
     enabled: false
   nodes:
     region: us-east-1
     config: ruralz-control://edge-control-stream.ruralz.svc:8091,control-stream.shop.example:8091
   ```

To take the Cluster away from the relays, go the other way, so that no relay that starts meanwhile waits for a Cluster that it may not serve:

1. Uninstall the release of its Nodes, or point them at another address.
2. Take the Cluster and its entry out of the values of the relays, and upgrade that release.
3. Name the Clusters that stay, for each relay:

   ```bash
   ruralz control allow SERVER_ID prod-us-east
   ```

4. Take the entry out of the home release, and the Cluster out of `control/clusters.yaml` when nothing serves it any more.

### T10: hybrid managed Ruralz Control with self-hosted Nodes

A managed party (Ruralz Cloud, no milestone yet, OQ-vision-and-positioning-3, or a platform team) operates `ruralz-control` and its Control Store, the customer Nodes and the State Store: Control mode across a network boundary, per [Managed cloud](../vision/01-vision-and-positioning.md#managed-cloud):

- **Same binaries (P1).** Both sides run the public `ruralzd` and `ruralz-control` images: no fork, license key, feature gating or cloud-only hook.
- **One tenant per deployment** (pack section 1).
- **Crossings.** Nodes dial 8091 over mTLS, opening no inbound port. The managed side dials the customer's forge (write credentials only for write-back) and Plugin registry (online Plugin check, and the pull-through relay Nodes pull Plugins through); the forge sends webhooks to 8090 (private forges and registries: OQ-deployment-topologies-10). Secrets and State Store data stay with the customer.
- **Customer-held trust root.** The customer SHOULD keep the offline anchor-set key (OQ-deployment-topologies-9).
- **Exit.** The customer moves to a self-hosted T3 with `ruralz control backup` on the managed side and `ruralz control restore` on its own, by steps 3 to 8 of the [Region loss runbook](04-high-availability-and-disaster-recovery.md#region-loss), where its trust root signs the new anchor set and the retirement record. The managed side hands over the backup, its Node revocation list and the key-encryption key, which the restored deployment names in `previousKeyEncryptionKeyFile` beside a new one of the customer's; `backup.recipientFiles[]` SHOULD hold a public key of the customer's from the start. Nodes serve throughout: those the backup holds continue under their identity, and later ones re-enroll. The first Node that dials a managed replica again retires the managed deployment with that record ([A retired deployment](../architecture/04-control-plane-and-gitops.md#a-retired-deployment)).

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

Ports follow pack 8.4; Ruralz Control never dials a Node, and Nodes never dial each other. A regional relay, Planned (M4: Multi-region), opens 8091 and 9902 alone.

| Port | Process | Who connects | Exposure | Authentication | Planned |
|---|---|---|---|---|---|
| 8080 TCP | `ruralzd` | Clients via the balancer | Client networks | Consumer credentials per Policy | |
| 8443 TCP | `ruralzd` | Clients via the balancer | Client networks | TLS; Consumer credentials | |
| 8443 UDP | `ruralzd` | HTTP/3 clients when `http3: true`, which FIPS 140-3 mode refuses | Client networks, through a UDP balancer that keeps a client's address and port on one Node | QUIC with TLS 1.3; Consumer credentials | |
| 1883 TCP | `ruralzd` | Devices via the balancer, where the Bundle has an `mqtt` listener on it | Behind a balancer that terminates TLS, since the port is cleartext | The credential in the CONNECT of each device | Planned (M4: Event ingress) |
| 8883 TCP | `ruralzd` | Devices via the balancer, where the Bundle has an `mqtts` listener on it | Client networks | TLS; the credential in the CONNECT, or a client certificate | Planned (M4: Event ingress) |
| 9901 TCP | `ruralzd` | Probes, scrapers, operators | Operator networks; binds all interfaces, so network policies SHOULD fence it | Only `/healthz` and `/readyz` unauthenticated ([Admin ports](../architecture/08-security-and-identity.md#admin-ports)) | |
| 8090 TCP | `ruralz-control` | Operators, CI, forge webhooks; in T4 the chart's bootstrap and replacement Jobs | Operator networks; the forge; in T4 the release's namespace | Sessions or tokens, RBAC, audit log; HMAC for webhooks | |
| 8091 TCP | `ruralz-control` | Every Node; on a regional relay those of its Clusters | Node networks, L4 passthrough | mTLS, per-Node certificates; for `Enroll`, a one-time token or, in T4, a projected service account token | |
| 8092 TCP | `ruralz-control` | Other replicas; the relays of other Regions; `ruralz control join` of a new one of either | Replica networks, and those of the relays, which an L4 load balancer may lead there; with the Control Store in PostgreSQL those of the relays alone | mTLS peer certificates, whose role opens the [classes](../architecture/04-control-plane-and-gitops.md#the-classes-of-8092) of a replica or of a relay; for `Join`, a one-time token; Node certificates rejected | Relays Planned (M4: Multi-region) |
| 8093 TCP | `ruralz-control` | The Kubernetes API server, in T4 with CRDs from `ruralz.io/v1beta1` | The cluster's control plane only | TLS with a server certificate of the server CA; no client credential, since the API server presents none by default; it converts `ConversionReview` objects, holds no state and serves no other path | |
| 9902 TCP | `ruralz-control` | Probes, scrapers, operators | As 9901 | As 9901 | |

| Flow | From | To | Topologies |
|---|---|---|---|
| State Store calls, TLS, authenticated | Nodes | Own Cell's State Store only | With `redis` |
| Pulls by digest | Nodes, CI, Ruralz Control | OCI registry or mirror | Revisions: T2, T6; Plugins: Nodes in file mode, and in Control mode each replica and regional relay for the Nodes that it serves |
| Git reads, write-back pushes | Ruralz Control leader, CI | Git forge | T3, T4, T7 to T10 |
| Control Store in PostgreSQL, over TLS with the certificate checked, Planned (M4: Multi-region) | Every `ruralz-control` replica | Its database, TCP 5432 unless the connection string says otherwise | T3 to T5, T7 to T10, with `controlStore.driver: postgres` |
| The state of their Clusters, what their Nodes report and ask, and content, Planned (M4: Multi-region) | The regional relays | 8092 of the home Region's replicas, or a load balancer that passes TCP through to it | T9 |
| CRD watch and status; service account issuer discovery and keys; conversion webhook | Ruralz Control leader; API server | Kubernetes API or the cluster's OIDC issuer; 8093 of the `ruralz-control` pods | T4 |
| Pod status, join tokens, fingerprints, install marker; the CRDs after an uninstall; REST calls that mint a token or remove a voter | The chart's Jobs | Kubernetes API; 8090 of the `ruralz-control` pods | T4 |
| Join tokens, the removal of lost relays and the fingerprints, Planned (M4: Multi-region) | The replacement Job of a [release of relays](#a-release-of-relays) | 8090 of the home Region, at the address of `control.relay.home.api` | T9 |
| Secret, discovery reads | Nodes | Kubernetes API or Vault | Those providers |
| Upstream calls, JWKS, telemetry | Nodes; Ruralz Control telemetry | Upstreams, IdPs, OpenTelemetry collector | All |

The API server calls 8093 from the network of the cluster's control plane, which on a managed cluster a firewall may keep to a few ports of the pods; such a cluster needs a rule for TCP 8093 ([source](https://docs.cloud.google.com/kubernetes-engine/docs/how-to/private-clusters)). A network policy that admits 8093 names that network by its addresses, since no pod selector matches the API server. Where the port stays closed, the leader finds that the API server reads no object through the webhook and takes it out of the CRDs ([Conversion webhook](../architecture/04-control-plane-and-gitops.md#conversion-webhook)).

A host whose Nodes serve HTTP/3 needs `net.core.rmem_max` and `net.core.wmem_max` of at least 7 MiB (target), the UDP buffers quic-go asks for ([source](https://github.com/quic-go/quic-go/wiki/UDP-Buffer-Sizes)). They are settings of the host: a container or pod reads them and cannot raise them. On a VM `99-ruralzd.conf` sets both to 7 MiB ([T5 and T6](#t5-and-t6-vms-with-systemd-and-edge-sites)); it sorts late among the files of `/etc/sysctl.d/`, so a host that needs more sets it there. A Node that gets a smaller receive buffer logs a warning and serves on.

Balancers follow [L4 load balancing](../architecture/11-scalability-and-distributed-state.md#l4-load-balancing): `/readyz` checks on 9901, TLS passthrough, no stickiness, idle timeout above the Node's 120 s (target), 30 to 60 s slow start (target). Across Regions only 8091, 8092, telemetry, backups, the replication of a Control Store's database, configured Upstreams and calls to a single-Region forge, registry or 8090 cross.

## Bootstrap and enrollment

### File-mode bootstrap

A file-mode Node needs no Enrollment: at first boot it creates `node.id` under `${RURALZ_DATA_DIR}/identity/`, loads `RURALZ_CONFIG`, resolves every `secretRef` and boots a valid Bundle, else Last-Known-Good, else stays not ready (pack 8.2); signed pulls need a process-configuration trust policy ([Security and identity](../architecture/08-security-and-identity.md)).

### Control-mode bootstrap

This order brings up T3, T4, T5 and T10; later Nodes repeat steps 6 to 8.

1. **State Store.** Primary and replica with failover across zones, `noeviction` where limit keys live ([State Store availability](../architecture/11-scalability-and-distributed-state.md#state-store-availability)).
2. **First replica.** `ruralz control serve` on an empty Control Store creates or loads the CAs and leads, with the trust root's public key, Git source and Plugin trust policy from [process configuration](../architecture/04-control-plane-and-gitops.md#process-configuration); after install, no replica of any ordinal does. With the Control Store in PostgreSQL the database says which of several replicas that start is the first.
3. **First administrators and anchor set.** Steps 4 and 6 need an `admin` and a `security-admin`; creating the first uses the [bootstrap credential](../architecture/04-control-plane-and-gitops.md#bootstrap-credential): the chart's Secret in T4, else the `${RURALZ_DATA_DIR}/bootstrap-credential` file step 2 writes. Without `api.tlsCertFile`, the server CA issues the certificate of 8090: `ruralz` then takes `--ca-file` with a copy of a replica's `${RURALZ_DATA_DIR}/api/chain.pem`, which holds that CA, and other REST callers trust the same file. In T4, whose image has no shell to copy it with, `kubectl port-forward service/<release>-control-api 8090` serves 8090 at `https://localhost:8090`, a name that the certificate has. The chain it shows ends in the CA, which is the right one if its SHA-256 is `serverCaSha256` of the ConfigMap `<release>-enrollment-pins`; the chart's notes hold the commands. Each account's person redeems its enrollment token at `POST /api/v1/access/enroll` with a password of their own and scans the TOTP enrollment the answer returns. The deployment signs nothing (`RZ-CP-014`) before its first anchor set: the trust root's holder signs `nextAnchorSet` of `GET /api/v1/trust` offline with [`ruralz trust sign`](../reference/01-cli-and-api-surface.md#trust-root-verbs), and the `security-admin` uploads it in Ruralz Console Settings or at `POST /api/v1/trust/anchor-sets`.
4. **More replicas.** An `admin` gets a one-time join token from `POST /api/v1/replicas` or Ruralz Console; on the new host, `ruralz control join --peer <leader>:8092 --advertise <self>:8092 --join-token-file <file>` stores a peer certificate, then `serve` starts a voter once caught up. `join` runs only while the data directory lacks a peer certificate; after volume loss, `DELETE /api/v1/replicas/{serverId}` removes the old voter, then mint a token. In T4 the bootstrap Job mints the install's join tokens, and after volume loss the replacement Job does both ([Install and replacement of replicas](#install-and-replacement-of-replicas)). With the Control Store in PostgreSQL there is no token and no `join`: `serve` on an empty data directory, with the process configuration and the key-encryption key of the others and `RURALZ_ADVERTISE`, is a further replica.
5. **Environments and Clusters.** Commit `control/environments.yaml` and `control/clusters.yaml`; one Revision per Environment is signed.
6. **Enrollment token.** A `security-admin` runs `ruralz node token --cluster prod-eu-west`: one-time, valid 1 hour (target), pinning the 8091 server CA and trust root. T4 pods need none: each enrolls with its projected service account token, pinned by the bootstrap Job's fingerprint ConfigMap ([Enrollment per topology](#enrollment-per-topology)).
7. **Node start.** Started with `RURALZ_CONFIG=ruralz-control://HOST:8091` and `RURALZ_ENROLLMENT_TOKEN_FILE` naming the step 6 token ([Node process configuration](../architecture/04-control-plane-and-gitops.md#node-process-configuration)), the Node generates a key pair and calls `Enroll` on 8091. The Nodes of a T4 release start as soon as the bootstrap Job wrote the fingerprints, usually before steps 3 and 5, and ask again, at most a minute apart (target), until both are done.
8. **First delivery.** It persists its identity, opens the Control Stream, activates its Cluster's Snapshot and ACKs; `/readyz` returns 200. A Cluster's first Revision reaches all of its Nodes at once, whatever `Cluster.spec.rollout` says.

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
| T10 | Customer `security-admin` or job, on the managed side | Customer disks | Also on exit, of a Node the backup does not hold |

Ruralz Control trusts T4 pods through process configuration `enrollment.serviceAccounts[]`, applied on reload: each entry has a `cluster`, the OIDC `issuer` URL, an `audience`, the `subjects[]` it admits as `NAMESPACE/NAME` and an optional `caFile`, the CA bundle for reaching the issuer. A pod enrolls into the entry's Cluster when that issuer signed its token for that audience and one of those subjects; the chart's Nodes present tokens of the service account `<release>-nodes` for the audience `ruralz-control`. The pod's `RURALZ_ENROLLMENT_TOKEN_FILE` names its projected token, and the same projected volume carries the ConfigMap the bootstrap Job writes with the fingerprints of the 8091 server CA and the trust root, which pin the pod's first dial as a minted token's fingerprints do. That ConfigMap, `<release>-enrollment-pins`, holds the keys `serverCaSha256` and `trustRootSha256`, projected as files beside the token, and the Node reads them from the token file's directory; the bootstrap Job writes it, and the replacement Job's CronJob rewrites it whenever Ruralz Control serves other fingerprints, as after a rebuild. A release of Nodes alone gets the ConfigMap from the operator, with the fingerprints `GET /api/v1/trust` of the Ruralz Control its Nodes dial reports.

Ruralz Control reads the keys of the cluster it runs in from that cluster's API server, as its own service account. The issuer of any other cluster must serve its discovery document and keys to Ruralz Control without credentials: a managed service's public issuer does, and for an API server that is its own issuer an administrator binds the ClusterRole `system:service-account-issuer-discovery` to the group `system:unauthenticated` ([source](https://kubernetes.io/docs/tasks/configure-pod-container/configure-service-account/#service-account-issuer-discovery)); the entry's `caFile` then holds that cluster's CA. The two documents hold public keys only. The `audience` SHOULD name Ruralz Control alone, never the API server, so that a token taken from an `Enroll` opens nothing else.

In a [release of relays](#a-release-of-relays), Planned (M4: Multi-region), the replacement Job writes the fingerprints that the home Region reports. The entry that admits the release's Nodes stands at its relays and at the replicas of the home Region alike. A Node that enrolls at its [second address](../architecture/04-control-plane-and-gitops.md#a-second-address) presents its token to the home Region itself, which then reads the keys of the issuer too.

`Enroll` rate limits and lockouts are keyed by source address, an IPv6 address by its /64, plus the token's Cluster: 10 failures in 10 minutes (target) lock out only that pair, so behind NAT (T10, many T4 clusters) or in one /64 a Cluster's Nodes share a limit and lockout while other Clusters there keep theirs. Each Cluster's rate MUST cover its largest scale-out step per egress address or /64, such as growing from 10 to 100 Nodes in 2 minutes, 90 Enrolls (target); mint tokens just in time and alert on RZ-CP-001 bursts. A serving Node refused with `RZ-CP-003`, after an expiry, restore or rebuild, re-enrolls in the background without leaving service ([HA and DR](04-high-availability-and-disaster-recovery.md#re-enrollment-after-a-restore-or-rebuild)).

One source address, an IPv6 address by its /64, may send 20 `Enroll` requests a second for a Cluster after a burst of 100 (target), so that step passes at once and a larger one at the leader's pace ([Enrollment and mTLS](../architecture/04-control-plane-and-gitops.md#enrollment-and-mtls)). A Node refused for the rate tries again by itself. A job that mints more than 1,000 tokens an hour for one Cluster (target) needs a higher `enrollment.mintingQuota`, and a Cluster of more than 10,000 Nodes (target) a higher `enrollment.nodeCap` ([process configuration](../architecture/04-control-plane-and-gitops.md#process-configuration)).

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
| `GOMEMLIMIT` | 90% of the container limit (target), which `ruralzd` and `ruralz-control` set themselves where it is unset; for a Node at least max(M_node, M_flood) | [Capacity planning](03-capacity-planning.md#formulas) |
| Nodes per Cluster | At least three in two or more equal zones (target), scaling out at 40% CPU with two zones, 53% with three, 60% with four (target); unequal zones at 80% × (N − N_largest_zone) / N (target) | [Autoscaling signals](../architecture/11-scalability-and-distributed-state.md#autoscaling-signals) |
| Nodes per Cell | 1,000 at most (target) | [Cell sizing](../architecture/11-scalability-and-distributed-state.md#cell-sizing) |
| State Store calls per Cell | 800,000 per second (hypothesis), binding at about 160 Nodes of 5,000 calls per second (hypothesis) | [Bottlenecks](../architecture/11-scalability-and-distributed-state.md#cell-and-cluster-bottlenecks) |
| State Store shards per Cell | 16 at most (target); GCRA at 50% of about 100,000 calls per second each (hypothesis); memory at 70% of `maxmemory` (target) | Cell sizing |
| State Store client limit | Above 10 × N_serving, a MUST above 900 Nodes (target) | Same |
| Ruralz Control voters | Three, or five to survive two failures (target). With the Control Store in PostgreSQL, two or more replicas, of which one is enough | [Sizing and failover](../architecture/04-control-plane-and-gitops.md#sizing-and-failover) |
| Ruralz Control replicas; relays per Region | ceil(N / 5,000) + 1 across zones, at least the voters, N counting relay-served Nodes; relays by the same rule with N_region, at least two (hypothesis), at most 64 in a deployment (target) | [Scaling Ruralz Control](../architecture/11-scalability-and-distributed-state.md#scaling-ruralz-control-and-the-state-store) |
| Nodes per Ruralz Control deployment | 10,000, counting every Environment and relay-served Node (target) | [Heartbeat](../architecture/04-control-plane-and-gitops.md#heartbeat-and-backpressure) |
| `${RURALZ_DATA_DIR}` volume | 1 GiB (hypothesis) | [Capacity planning](03-capacity-planning.md) |
| Ruralz Control replica | 2 vCPU and 4 GiB (hypothesis) for Snapshots in flight, send queues, Raft log and Revisions; a volume of 20 GiB (target) | Same |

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
                     + 512 MiB maxBufferedBytes + about 490 MiB state tables ≈ 3.2 GiB (hypothesis)
                     idle connections only
GOMEMLIMIT           ≥ max(M_node, M_flood), M_flood holding 6,250 MiB of in-flight
                     units on every Node, so the container exceeds 4 GiB               (hypothesis)
maxReplicas bound    ≤ shards × 50,000 / (per-Node rps × blocking calls per request)
                     RA-2: ceil(30 × 16,960 × 1 / 50,000) = 11 shards, within 16        (hypothesis)
```

`maxReplicas` MUST NOT exceed that bound (hypothesis); autoscaling misses State Store saturation, so alert on script CPU, the Cell sizing signal.

## Reference architectures

### RA-1: single team on VMs in file mode

One team's internal APIs in one Region.

| Component | Count and placement | Notes |
|---|---|---|
| Nodes | Four VMs, two per zone, systemd (T5); peak CPU at most 40% each (target) | Last-Known-Good on local disk |
| Configuration | CI: `ruralz bundle validate`, `ruralz bundle build` and `ruralz bundle push --oci <registry>/<repository>:<tag>`, Sigstore-signed, each with `--env prod --environments control/environments.yaml`, which push needs to render without Ruralz Control | Nodes poll with jitter, pull by digest, verify offline |
| State Store | `redis` primary and replica across zones | Rate Limits exact per Cell |
| Load balancer | L4 on 8080 and 8443, `/readyz` checks on 9901 | TLS passthrough |

Failure behavior: a lost zone leaves two Nodes under 80% CPU (target); a registry outage stops changes, not traffic.

### RA-2: single-Region production on Kubernetes

A platform team serving product teams in one Region.

| Component | Count and placement | Notes |
|---|---|---|
| Ruralz Control | Three pods in three zones | Hourly `ruralz control backup` (target) off-cluster, revocation list exported beside it (proposed) |
| Nodes | HorizontalPodAutoscaler, 6 to 30 pods, at least two per zone (target) | Ceilings c per limit (T4) from `requests` / 30, admitting 20% at 6 healthy pods and c per pinned client, to `requests` / 3, failing open up to 10 × `requests` (target) |
| Environments and Clusters | `staging` and `prod`, one Cluster each; `prod` `Environment.spec.promotion`: `from: staging`, `requireApproval`; its `Cluster.spec.rollout`: `strategy: canary`, `canary: {percent: 10, bake: 15m}` | Git sources; CRDs off |
| State Store | One per Cluster: 11 shards for 30 pods, each with a replica across zones (hypothesis, Sizing defaults) | Each Cluster is a Cell; script CPU alerts |
| Network | LoadBalancer Node Service; 8091 passthrough; 8090 behind an Ingress | Network policies keep 9901, 9902 and 8092 internal |

Failure behavior: a lost zone leaves at least four Nodes under 80% CPU at unchanged load (target), its stranded pods blocking scale-out until the [stranded pod runbook](04-high-availability-and-disaster-recovery.md#stranded-pods-on-kubernetes) force-deletes them (T4); a Ruralz Control outage freezes Rollouts and the Node count, not traffic; a bad Revision stops at the canary Nodes of `prod`.

### RA-3: multi-region active-active with Cells

A public API in two Regions with residency constraints, Planned (M4: Multi-region).

| Component | Count and placement | Notes |
|---|---|---|
| Home Region | Ruralz Control, three voters; Cells | Hourly backups (target) with the revocation list, copied to the second Region |
| Second Region | Cells; relays per Sizing defaults, at least two (hypothesis) | They hold no key of the deployment; the Nodes name them first and the home Region second ([T9](#t9-multi-region-with-cells)) |
| Cells | One Cluster and State Store each | No cross-Region State Store dial |
| Steering | Geo DNS or anycast; Region-pinned tenants for spend-bearing Quotas | Up to R × each limit (target) |
| Capacity | R / (R − 1) of each Region's peak share, 100% of global peak with two (target), per Cell resource (T9) | Autoscaler minimums hold it |
| Environments | `prod` shared, or `prod-eu` and `prod-us` for divided quotas | Shares render from `${VAR}` |

Failure behavior: a lost Region's traffic moves to pre-provisioned capacity. A lost home Region also holds Rollouts and Enrollment until `ruralz control restore` runs in the other Region ([HA and DR](04-high-availability-and-disaster-recovery.md)), which MUST supply the exported revocation list, else every Node re-enrolls in the background while serving, at about 20 per second per leader (hypothesis), with tokens minted in batches under the minting quota. The relays then [join anew](04-high-availability-and-disaster-recovery.md#a-relay-after-a-restore).

## Open questions

| ID | Question | Options | Owner | Blocking? |
|---|---|---|---|---|
| OQ-deployment-topologies-3 | What happens to scaled-in Nodes' identities and volumes? | (a) Kept until certificates expire (current); (b) revoked after disconnection; (c) deleted and revoked | control-plane-and-gitops | No |
| OQ-deployment-topologies-4 | What changes serial promotion at the edge (T6)? | (a) Parallel waves (OQ-control-plane-and-gitops-4 (c)); (b) skipping failed Clusters, or lag-tolerant plans; (c) fewer, larger Clusters; (d) file mode (current) | control-plane-and-gitops | No |
| OQ-deployment-topologies-9 | In T10, who holds the offline trust-root key and Plugin trust policy? | (a) The customer (proposed), the root staying offline as in every deployment ([Revision signing](../architecture/04-control-plane-and-gitops.md#revision-signing-and-verification)); (b) the managed party | security-and-identity | No |
| OQ-deployment-topologies-10 | How does a managed Ruralz Control reach a forge or registry refusing inbound connections? | (a) Customer CI pushes Bundles and runs the Plugin check; (b) reachable mirrors; (c) both | deployment-topologies | No |
| OQ-deployment-topologies-14 | How does the chart scale in only below half of every threshold? | (a) Scale-down policies only (current); (b) an external autoscaler | deployment-topologies | No |
| OQ-deployment-topologies-21 | Can small Nodes get a lower connection ceiling? | (a) Fixed (current, OQ-data-plane-1 (a)); (b) or (c) of OQ-data-plane-1, with OQ-capacity-planning-5 | data-plane | No |
| OQ-deployment-topologies-22 | Should a declared per-Node cap bound the derived ceiling, min(derived, cap), not replace it? | (a) Yes (proposed); (b) replace (current) | traffic-management-and-resilience | No |
