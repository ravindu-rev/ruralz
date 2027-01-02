---
id: ADR-0016
title: "Kubernetes packaging: Helm chart and CRDs mirroring kinds, Gateway API deferred"
status: accepted
---

# ADR-0016: Kubernetes packaging: Helm chart and CRDs mirroring kinds, Gateway API deferred

## Context and problem statement

Ruralz runs without Kubernetes (P2), but topology T4 in [Deployment topologies](../operations/01-deployment-topologies.md#t4-kubernetes-with-helm-hpa-and-crds) installs it with a chart and declares configuration as Kubernetes objects. Gateway API, the Kubernetes routing specification, is at v1.6.1 and publishes a conformance suite ([source](https://gateway-api.sigs.k8s.io/implementations/)). Under P1, Kubernetes-native authoring MUST NOT sit behind a license key.

The [Configuration model](../architecture/02-configuration-model.md#kubernetes-mapping) already uses the Kubernetes envelope, and Kubernetes rejects a CRD group without a dot. The question: which Kubernetes API carries configuration, and who reads it, without a second schema, a second Revision pipeline, or CRD access on Nodes?

## Decision drivers

- **One schema** ([ADR-0003](0003-configuration-format.md)): a Kubernetes form MUST translate to the Bundle form, and equal rendered resources MUST yield one Revision digest from any source.
- **P2, P3, P4 and P9**: `ruralzd` needs no Kubernetes API to obtain configuration ([principles](../vision/01-vision-and-positioning.md#principles)); an API server outage never reaches the request path, and Nodes keep their active Revision.
- **P5, Git is the source of truth**: an Environment's primary source is a Git path unless process configuration binds a namespace instead; every source is audited, and anything else, such as `ruralz bundle push`, is visible as Drift.
- **P1, everything is free**: the chart, CRDs and images are Apache-2.0, with no license check.
- **Coverage**: every kind reaches Kubernetes, including `Plugin`, `AIProvider` and `AIModel`.
- **Timing**: the Helm chart and CRDs ship with Ruralz Control.

## Considered options

1. **Helm chart and mirrored CRDs, Gateway API deferred**: one CRD per kind in the group `ruralz.io`, watched only by Ruralz Control.
2. **Gateway API conformance first**: `GatewayClass`, `Gateway` and `HTTPRoute` carry configuration, with Ruralz Policies as policy CRDs attached through `targetRefs` ([source](https://gateway-api.sigs.k8s.io/reference/policy-attachment/)).
3. **Helm chart only**: Kubernetes installs use Git or OCI sources (T2, T3); no CRDs, so no Kubernetes-native authoring.
4. **CRDs read by every Node**: `ruralzd` watches CRDs through dynamic informers, a list-and-watch per kind ([source](https://pkg.go.dev/k8s.io/client-go/informers/discovery/v1)), option (b) of OQ-configuration-model-2.

## Decision outcome

Chosen option: "Helm chart and mirrored CRDs, Gateway API deferred", because it is the only option that keeps one schema and one Revision pipeline for every source, exposes every kind, keeps CRDs and configuration delivery off Nodes and ships with Ruralz Control. It matches the foundation pack section 7 Kubernetes row, and [Deployment topologies](../operations/01-deployment-topologies.md#t4-kubernetes-with-helm-hpa-and-crds) owns the chart objects.

| Element | Rule | Planned |
|---|---|---|
| Chart | `oci://ghcr.io/ravindu-rev/charts/ruralz` at the product version, Apache-2.0 and Sigstore-signed ([Release artifacts](../engineering/04-release-versioning-and-compatibility.md#release-artifacts)). It installs `ruralz-control` and Nodes, or Nodes alone, as StatefulSets with separate image tags and two upgrades, Ruralz Control first; in a Region other than that of the replicas its `ruralz-control` pods are relays, Planned (M4: Multi-region) ([a release of relays](../operations/01-deployment-topologies.md#a-release-of-relays)); Ruralz Control replicas roll one at a time through StatefulSet partitions, each step gated on readiness and leadership transfer. `values.schema.json` validates its values, two maps closed to unknown keys ([chart values](../operations/01-deployment-topologies.md#chart-values)): `control`, whose `config` is Ruralz Control's process configuration file with the CRD bindings, and `nodes`, whose `config` is the Node's `RURALZ_CONFIG`, its scheme selecting the mode. No value holds a secret: the operator's Secrets have fixed names | |
| Chart helper | `ruralz-control-kube`, a program only the `ruralz-control` image holds, decides on each volume whether a replica serves or joins, redeems its join token, and runs the two Jobs that mint the tokens and replace a lost replica or relay, so both join without an operator ([Install and replacement of replicas](../operations/01-deployment-topologies.md#install-and-replacement-of-replicas)). It is no feature of Ruralz Control: every step is a REST call or a CLI verb an operator can run without Kubernetes (P2). A third Job, which Helm runs after an uninstall, takes the conversion webhook of the release out of the CRDs | |
| CRDs | `ruralz-crds.yaml`, generated into `deploy/crds/` from the rendered JSON Schema view: one CRD per kind, group `ruralz.io`, category `ruralz`, with every version the release serves: `v1beta1`, the one to write and the one objects are stored in, and the deprecated `v1alpha1`. Kind names are unchanged; short names are `rz` plus the lower-case kind, except `rzgw` and `rzenv` (OQ-configuration-model-3 (a)). [Lowering](../engineering/02-repository-layout-and-conventions.md#kubernetes-definitions) inlines `$ref` (recursion fails generation); checks with no structural equivalent, over the Kubernetes CEL cost budget or using Ruralz-only variables run only in Ruralz Control, which the generator lists in `deploy/crds/control-only-checks.md` | |
| CRD translation | Of `metadata`, `name`, `labels` and `annotations` stay; the rest, which the API server and controllers set, and `status` are dropped. Otherwise only the group changes. One bound namespace becomes one Bundle holding exactly one `Gateway` (RZ-CFG-016); `Environment` and `Cluster` are cluster-scoped. `x-ruralz-validations` and the rules on which fields go together become `x-kubernetes-validations` where lowering allows; `${VAR}` in non-string fields is rejected; a status subresource carries `Accepted`, `ResolvedRefs` and `Programmed` ([Status conditions](../architecture/02-configuration-model.md#status-conditions-in-the-crd-path)) | |
| Reader | Only the Ruralz Control leader watches CRDs, off until process configuration binds a namespace to an Environment. It assembles a namespace into a Bundle and runs the Git pipeline once its object set is quiet for a 5 s debounce window (target), or 60 s after the first change (target), so one multi-object apply yields one Revision ([CRD sources](../architecture/04-control-plane-and-gitops.md#crd-sources)). `ruralzd` never reads CRDs (OQ-configuration-model-2 (a)); without Ruralz Control, Kubernetes installs use T2 | |
| CRD source | One primary source per Environment, a Git path or one bound namespace, whose CRD objects Ruralz Control converts and assembles into a Bundle through the same Revision pipeline as a Git path. A namespace source is a normal source: its object sets build Revisions and promote through `promotion.from` and `requireApproval` with the same gates and audit as commits, so it shows no Git divergence Drift | |
| CRD versions | While only `ruralz.io/v1alpha1` is served, `conversion.strategy: None` needs no webhook. From `ruralz.io/v1beta1`, every Ruralz Control replica serves the [conversion webhook](../architecture/04-control-plane-and-gitops.md#conversion-webhook) on port 8093 ([Network and ports](../operations/01-deployment-topologies.md#network-and-ports)). `ruralz-crds.yaml` leaves `spec.conversion` out, because no file can know the Service and the CA of a deployment; the leader names both there, once every version of the CRD converts. A new served version applies only after finalize, when every replica runs N, and becomes the storage version no earlier than the next minor. The leader reads objects in the version that the API server stores, whichever the CRDs say ([CRD sources](../architecture/04-control-plane-and-gitops.md#crd-sources)), so CRDs that only change it may come before or after the replicas of their release and change no Revision | |
| Gateway API | No conformance work; a later adapter would map Gateway API objects to existing kinds (OQ-vision-and-positioning-4) | Not planned within M0 to M5: mirrored CRDs already expose every feature |

*Figure 1: the CRD path; dashed edges are off the request path.*

```mermaid
flowchart LR
    helm["Helm chart: oci://ghcr.io/ravindu-rev/charts/ruralz"]
    crds["ruralz-crds.yaml: ten CRDs of the group ruralz.io"]
    users["Kubernetes users, Helm and GitOps tools"]
    api["Kubernetes API server"]
    git["Git repository"]
    subgraph ctl["Ruralz Control (ruralz-control)"]
        subgraph lead["Leader only; a new leader rebuilds only namespaces whose source digest changed"]
            watch["CRD watch, bound namespaces only"]
            asm["Debounce, then assemble one namespace into a Bundle, group ruralz.io to ruralz"]
            pipe["Git pipeline: validate, render, sign Revision, Rollout"]
            names["Names the webhook in the CRDs"]
        end
        conv["Conversion webhook on every replica, from ruralz.io/v1beta1"]
    end
    nodes["Nodes: ruralzd, no CRD access"]
    helm --> ctl
    helm --> nodes
    crds --> api
    users -->|"apply CRD objects"| api
    api -.->|"watch events"| watch
    watch --> asm
    asm --> pipe
    git -.->|"other Environments"| pipe
    names -.->|"spec.conversion"| api
    api -.->|"conversion requests"| conv
    pipe -.->|"changed status conditions"| api
    nodes -.->|"Control Stream, Node dials 8091"| pipe
    nodes -.->|"EndpointSlice and provider: kubernetes Secret watches only"| api
```

*Figure 2: one CRD change from apply to `Programmed`.*

```mermaid
sequenceDiagram
    autonumber
    participant U as Kubernetes user
    participant A as Kubernetes API server
    participant C as Ruralz Control leader
    participant N as Nodes of the Environment's Clusters
    U->>A: apply a Route in a bound namespace
    A->>A: structural schema and emitted x-kubernetes-validations only
    A-->>C: watch event
    C->>C: wait until the object set is quiet, at most the maximum delay
    C->>C: assemble the namespace, full validation pipeline
    alt validation fails
        C->>A: Accepted False (InvalidSpec) or ResolvedRefs False (RefNotFound)
        Note over N: Nodes keep their active Revision
    else validation passes
        C->>C: record and sign the Revision, start Rollouts
        C->>N: Snapshot or delta over the Control Stream
        N-->>C: ACK or NACK
        C->>A: Programmed True once every target Cluster is complete
    end
```

### Consequences

- Good, because one schema drives CLI, Ruralz Control and CRDs, so equal rendered resources yield one Revision and diagnostics from any source.
- Good, because every feature is reachable with `kubectl` and GitOps tooling, free under P1.
- Good, because an API server outage stops new CRD changes and freezes EndpointSlice discovery and `provider: kubernetes` secret refresh at their last state, while running Nodes keep their active Revision (P9); a Node restarted meanwhile stays not ready if it needs such a secret (pack 8.5).
- Good, because authors of Bundle kinds need only namespace-scoped RBAC; only authors of cluster-scoped `Environment` and `Cluster` objects need cluster-scoped rights, and no chart component reads Secrets cluster-wide.
- Good, because a namespace-sourced Environment gets the promotion chain, approvals, canaries and audit of a Git-sourced one.
- Bad, because Ruralz stays off the Gateway API conformance list until it implements the specification ([source](https://gateway-api.sigs.k8s.io/implementations/)), and users learn Ruralz kinds instead of a portable `HTTPRoute`.
- Bad, because admission checks only the structural schema and emitted `x-kubernetes-validations`: reference and slot errors appear only as conditions after apply, and Plugin `configSchema` rules run only in Ruralz Control, since Policy `config` is schemaless in the CRD.
- Bad, because client-side `kubectl apply`, Helm and Argo CD metadata change the digest of equal resources, and a non-atomic apply slower than the debounce window can expose an intermediate object set.
- Bad, because an object records no user, only field managers, which name themselves: the authors of a CRD change are never verified, so where approval is required it always needs two distinct approvers.
- Bad, because once a second version is served an object cannot be read in a version that it is not stored in while every Ruralz Control replica is down, and a kind with objects stored in two versions, as after a change of the storage version, cannot be listed in either. The leader also needs the right to read and change the ten CRDs, which are cluster-scoped, and an uninstall that leaves the CRDs in place needs a Job, with that right too, to take the webhook out of them.

### Confirmation

- **Generated drift check**: the PR pipeline regenerates `deploy/crds/` and fails on any difference from the committed files ([PR pipeline](../engineering/03-testing-and-quality-strategy.md#pr-pipeline)).
- **Chart tests**: the PR pipeline lints the chart strictly, decodes every object it renders into the Kubernetes API types, and installs and replaces replicas with the real binaries in the rendered pod specs ([Helm chart suite](../engineering/03-testing-and-quality-strategy.md#helm-chart-suite)).
- **Equivalence test**: the golden-corpus example Bundle rendered for `prod`, applied by `kubectl apply --server-side` without tool labels or annotations to a bound namespace in kind (Kubernetes in Docker), MUST yield its Git render's digest and RZ-CFG diagnostics ([Golden tests](../engineering/03-testing-and-quality-strategy.md#golden-tests)); once the translation drops tool-managed labels and annotations, it MUST also cover Helm and client-side applies, and objects applied and read in each served version through the webhook. The tests of `internal/control/crd` hold the translation and the assembly alone to the same digest, for both example Bundles in every Environment.
- **Upgrade test**: the [Ruralz Control suite](../engineering/03-testing-and-quality-strategy.md#ruralz-control-suite) upgrades a deployment that reads a namespace, with `ruralz-crds.yaml` applied in [Release artifacts](../engineering/04-release-versioning-and-compatibility.md#release-artifacts) order. A served version added before finalize MUST be reported and MUST leave the CRDs without a webhook. In either order, and back to N-1, every object stays readable, the same objects yield the same Revision in both versions, and no request to a Node fails. A second test holds a change of the storage version to the same: the CRDs before the replicas and after them, there and back, with objects stored in both versions. A test on the API servers of Kubernetes holds what the leader makes of that change to what they do.
- **Amendment trigger**: a pull request adding a Gateway API resource, a CRD reader outside Ruralz Control, or a CRD field absent from the Configuration model MUST amend this ADR.

## Pros and cons of the options

### Helm chart and mirrored CRDs, Gateway API deferred

- Good, because the translation changes only the group, so no second schema exists.
- Good, because Kubernetes stays optional and configuration delivery stays off Nodes.
- Bad, because Ruralz must write CRD status and run the conversion webhook.

### Gateway API conformance first

- Good, because conformance gives users a portable, well-known API, with v1.6.0 making TCPRoute and UDPRoute GA ([source](https://github.com/kubernetes-sigs/gateway-api/releases/tag/v1.6.0)).
- Bad, because AI models, Token Budgets and WASM Plugins still need implementation-specific policy CRDs beside the standard resources.
- Bad, because `targetRefs` attach in reverse, so a new Policy could silently change any Route, which forward references forbid ([Attachment and precedence](../architecture/02-configuration-model.md#attachment-and-precedence)).
- Bad, because Bundles outside Kubernetes (P2) would still need the Ruralz kinds, leaving two models.

### Helm chart only

- Good, because it needs no CRD watch or conversion webhook.
- Bad, because Kubernetes users get no native authoring and must manage Bundles outside the cluster API.

### CRDs read by every Node

- Good, because Kubernetes installs would need no Ruralz Control.
- Bad, because each Node would add ten CRD watches to the EndpointSlice watches it already holds, so API server load and RBAC grow with Node count.
- Bad, because Nodes would skip Revision signing, canaries, audit and Drift, breaking P5 and the one-mode rule of the [System overview](../architecture/01-system-overview.md#deployment-modes).

## More information

- Owning document: [Deployment topologies](../operations/01-deployment-topologies.md#t4-kubernetes-with-helm-hpa-and-crds); CRD mapping: [Configuration model](../architecture/02-configuration-model.md#kubernetes-mapping); CRD source and conversion: [Control plane and GitOps](../architecture/04-control-plane-and-gitops.md#crd-sources); non-goal 7 in [Vision and positioning](../vision/01-vision-and-positioning.md#product-non-goals).
- client-go is linked into both binaries and the chart's helper ([Tech stack and libraries](../engineering/01-tech-stack-and-libraries.md#library-catalog)); Nodes watch only EndpointSlices and `provider: kubernetes` Secrets.
- Revisit when OQ-vision-and-positioning-4 schedules conformance.
